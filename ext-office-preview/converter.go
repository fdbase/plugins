package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	backendAuto         = "auto"
	backendGotenberg    = "gotenberg"
	backendLocalSoffice = "local_soffice"
	backendUnoserver    = "unoserver"
)

// ConvertRequest describes a single source document to render as PDF.
type ConvertRequest struct {
	InputPath  string
	Filename   string
	Ext        string
	SinglePage bool
}

// ConvertResult summarizes the converted PDF output.
type ConvertResult struct {
	Backend  string
	PDFBytes int64
}

// BackendStatus describes the detected conversion backend health and capabilities.
type BackendStatus struct {
	ConfiguredMode string `json:"configured_mode"`
	ActiveBackend  string `json:"active_backend"`
	Healthy        bool   `json:"healthy"`
	Detail         string `json:"detail"`
	GotenbergURL   string `json:"gotenberg_url,omitempty"`
	SofficeBin     string `json:"soffice_bin,omitempty"`
	UnoserverBin   string `json:"unoserver_bin,omitempty"`
}

// Converter converts an Office document on disk into a PDF file at outputPath.
type Converter interface {
	ConvertToPDF(ctx context.Context, req ConvertRequest, outputPath string) (ConvertResult, error)
	Status(ctx context.Context) BackendStatus
}

// ConverterConfig configures the adaptive Gotenberg v9 + bare-metal LibreOffice converter.
type ConverterConfig struct {
	Backend                string // "auto" | "gotenberg" | "local_soffice" | "unoserver"
	GotenbergURL           string
	GotenbergBasicUser     string
	GotenbergBasicPassword string
	GotenbergAPIToken      string
	SofficeBin             string
	UnoserverBin           string
	UnoserverInterface     string
	UnoserverPort          int
	Timeout                time.Duration
	MaxPDFBytes            int64
	HTTPClient             *http.Client
}

// AdaptiveConverter routes conversions across Gotenberg v9, local unoserver, and local soffice.
type AdaptiveConverter struct {
	cfg        ConverterConfig
	gotenberg  *GotenbergConverter
	local      *LocalSofficeConverter
	unoserver  *UnoserverConverter
	httpClient *http.Client
}

// NewAdaptiveConverter builds a validated dual-backend Converter.
func NewAdaptiveConverter(cfg ConverterConfig) (*AdaptiveConverter, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.Backend))
	if mode == "" {
		mode = backendAuto
	}
	switch mode {
	case backendAuto, backendGotenberg, backendLocalSoffice, backendUnoserver:
	default:
		return nil, fmt.Errorf("unsupported backend mode %q (expected auto|gotenberg|local_soffice|unoserver)", cfg.Backend)
	}
	cfg.Backend = mode

	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.MaxPDFBytes <= 0 {
		cfg.MaxPDFBytes = defaultMaxPDFBytes
	}
	if strings.TrimSpace(cfg.UnoserverInterface) == "" {
		cfg.UnoserverInterface = "127.0.0.1"
	}
	if cfg.UnoserverPort <= 0 {
		cfg.UnoserverPort = 2003
	}

	hc := newHardenedHTTPClient(cfg.Timeout, cfg.HTTPClient)

	var gc *GotenbergConverter
	if strings.TrimSpace(cfg.GotenbergURL) != "" {
		var err error
		gc, err = NewGotenbergConverter(GotenbergConfig{
			BaseURL:       cfg.GotenbergURL,
			BasicUser:     cfg.GotenbergBasicUser,
			BasicPassword: cfg.GotenbergBasicPassword,
			APIToken:      cfg.GotenbergAPIToken,
			Timeout:       cfg.Timeout,
			MaxPDFBytes:   cfg.MaxPDFBytes,
			HTTPClient:    hc,
		})
		if err != nil {
			if mode == backendGotenberg {
				return nil, err
			}
			// In auto/local modes, ignore malformed optional Gotenberg URL only if explicitly empty;
			// if non-empty and invalid, return an error immediately so misconfiguration is surfaced.
			return nil, err
		}
	} else if mode == backendGotenberg {
		return nil, errors.New("gotenberg_url is required when backend=gotenberg")
	}

	lc := NewLocalSofficeConverter(cfg.SofficeBin, cfg.Timeout, cfg.MaxPDFBytes)
	uc := NewUnoserverConverter(cfg.UnoserverBin, cfg.UnoserverInterface, cfg.UnoserverPort, cfg.Timeout, cfg.MaxPDFBytes)

	return &AdaptiveConverter{
		cfg:        cfg,
		gotenberg:  gc,
		local:      lc,
		unoserver:  uc,
		httpClient: hc,
	}, nil
}

// ConvertToPDF converts req into outputPath using the configured or auto-selected backend.
func (a *AdaptiveConverter) ConvertToPDF(ctx context.Context, req ConvertRequest, outputPath string) (ConvertResult, error) {
	switch a.cfg.Backend {
	case backendGotenberg:
		if a.gotenberg == nil {
			return ConvertResult{}, errors.New("gotenberg backend is not configured")
		}
		return a.gotenberg.ConvertToPDF(ctx, req, outputPath)

	case backendUnoserver:
		return a.unoserver.ConvertToPDF(ctx, req, outputPath)

	case backendLocalSoffice:
		return a.local.ConvertToPDF(ctx, req, outputPath)

	case backendAuto:
		if a.gotenberg != nil {
			probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := a.gotenberg.HealthCheck(probeCtx)
			cancel()
			if err == nil {
				return a.gotenberg.ConvertToPDF(ctx, req, outputPath)
			}
		}
		if _, err := a.unoserver.resolveBinary(); err == nil {
			if res, err := a.unoserver.ConvertToPDF(ctx, req, outputPath); err == nil {
				return res, nil
			}
		}
		if _, err := a.local.resolveBinary(); err == nil {
			return a.local.ConvertToPDF(ctx, req, outputPath)
		}
		return ConvertResult{}, errors.New("no healthy conversion backend available (configure gotenberg_url or install soffice/libreoffice/unoserver)")

	default:
		return ConvertResult{}, fmt.Errorf("unsupported backend %q", a.cfg.Backend)
	}
}

// Status probes the active conversion backend and reports its availability.
func (a *AdaptiveConverter) Status(ctx context.Context) BackendStatus {
	st := BackendStatus{
		ConfiguredMode: a.cfg.Backend,
	}
	if a.gotenberg != nil {
		st.GotenbergURL = a.gotenberg.baseURL
	}
	if bin, err := a.local.resolveBinary(); err == nil {
		st.SofficeBin = bin
	}
	if bin, err := a.unoserver.resolveBinary(); err == nil {
		st.UnoserverBin = bin
	}

	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	switch a.cfg.Backend {
	case backendGotenberg:
		st.ActiveBackend = backendGotenberg
		if a.gotenberg == nil {
			st.Healthy = false
			st.Detail = "gotenberg_url not configured"
			return st
		}
		if err := a.gotenberg.HealthCheck(probeCtx); err != nil {
			st.Healthy = false
			st.Detail = scrubSecrets(err.Error(), a.cfg.GotenbergBasicPassword, a.cfg.GotenbergAPIToken)
			return st
		}
		st.Healthy = true
		st.Detail = "gotenberg v9 healthy"
		return st

	case backendUnoserver:
		st.ActiveBackend = backendUnoserver
		if st.UnoserverBin == "" {
			st.Healthy = false
			st.Detail = "unoconvert binary not found in PATH"
			return st
		}
		st.Healthy = true
		st.Detail = fmt.Sprintf("unoconvert ready (%s:%d)", a.cfg.UnoserverInterface, a.cfg.UnoserverPort)
		return st

	case backendLocalSoffice:
		st.ActiveBackend = backendLocalSoffice
		if st.SofficeBin == "" {
			st.Healthy = false
			st.Detail = "soffice/libreoffice binary not found in PATH"
			return st
		}
		st.Healthy = true
		st.Detail = "local LibreOffice soffice binary available"
		return st

	default: // auto
		if a.gotenberg != nil {
			if err := a.gotenberg.HealthCheck(probeCtx); err == nil {
				st.ActiveBackend = backendGotenberg
				st.Healthy = true
				st.Detail = "auto-selected gotenberg v9 backend"
				return st
			}
		}
		if st.UnoserverBin != "" {
			st.ActiveBackend = backendUnoserver
			st.Healthy = true
			st.Detail = fmt.Sprintf("auto-selected unoserver backend (%s:%d)", a.cfg.UnoserverInterface, a.cfg.UnoserverPort)
			return st
		}
		if st.SofficeBin != "" {
			st.ActiveBackend = backendLocalSoffice
			st.Healthy = true
			st.Detail = "auto-selected local LibreOffice soffice backend"
			return st
		}
		st.ActiveBackend = "none"
		st.Healthy = false
		st.Detail = "no reachable Gotenberg v9 endpoint or local soffice/unoconvert binary detected"
		return st
	}
}

// =============================================================================
// Gotenberg v9 Backend
// =============================================================================

// GotenbergConfig configures the Gotenberg v9 LibreOffice HTTP converter.
type GotenbergConfig struct {
	BaseURL       string
	BasicUser     string
	BasicPassword string
	APIToken      string
	Timeout       time.Duration
	MaxPDFBytes   int64
	HTTPClient    *http.Client
}

// GotenbergConverter converts Office documents via Gotenberg v9 /forms/libreoffice/convert.
type GotenbergConverter struct {
	baseURL       string
	basicUser     string
	basicPassword string
	apiToken      string
	timeout       time.Duration
	maxPDFBytes   int64
	httpClient    *http.Client
}

// NewGotenbergConverter creates a validated Gotenberg v9 converter.
func NewGotenbergConverter(cfg GotenbergConfig) (*GotenbergConverter, error) {
	u, err := validateHTTPServiceURL(cfg.BaseURL, "gotenberg_url")
	if err != nil {
		return nil, err
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.MaxPDFBytes <= 0 {
		cfg.MaxPDFBytes = defaultMaxPDFBytes
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = newHardenedHTTPClient(cfg.Timeout, nil)
	}
	return &GotenbergConverter{
		baseURL:       strings.TrimRight(u.String(), "/"),
		basicUser:     strings.TrimSpace(cfg.BasicUser),
		basicPassword: cfg.BasicPassword,
		apiToken:      strings.TrimSpace(cfg.APIToken),
		timeout:       cfg.Timeout,
		maxPDFBytes:   cfg.MaxPDFBytes,
		httpClient:    hc,
	}, nil
}

// HealthCheck probes Gotenberg's /health endpoint.
func (g *GotenbergConverter) HealthCheck(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.baseURL+"/health", nil)
	if err != nil {
		return err
	}
	g.applyAuth(req)

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gotenberg health probe failed: %s", scrubSecrets(err.Error(), g.basicPassword, g.apiToken))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gotenberg health returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// ConvertToPDF streams the source document to Gotenberg v9 /forms/libreoffice/convert
// and writes the resulting PDF to outputPath.
// For spreadsheets (.xlsx/.xls/.xlsm/.ods), Gotenberg v9's `singlePage=true` form field
// is sent automatically (never the deprecated `singlePageSheets`).
func (g *GotenbergConverter) ConvertToPDF(ctx context.Context, req ConvertRequest, outputPath string) (ConvertResult, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	srcFile, err := os.Open(req.InputPath)
	if err != nil {
		return ConvertResult{}, fmt.Errorf("open source file: %w", err)
	}
	defer srcFile.Close()

	safeName := sanitizeFilename(req.Filename, req.Ext)
	useSinglePage := req.SinglePage && isSpreadsheetExt(req.Ext)

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()

	go func() {
		var writeErr error
		defer func() {
			if closeErr := mw.Close(); closeErr != nil && writeErr == nil {
				writeErr = closeErr
			}
			_ = pw.CloseWithError(writeErr)
		}()

		if useSinglePage {
			// Gotenberg v9 canonical field name (replaces removed singlePageSheets).
			if err := mw.WriteField("singlePage", "true"); err != nil {
				writeErr = err
				return
			}
		}

		part, err := mw.CreateFormFile("files", safeName)
		if err != nil {
			writeErr = err
			return
		}
		if _, err := io.Copy(part, srcFile); err != nil {
			writeErr = err
			return
		}
	}()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, g.baseURL+"/forms/libreoffice/convert", pr)
	if err != nil {
		_ = pr.Close()
		return ConvertResult{}, fmt.Errorf("build gotenberg request: %w", err)
	}
	httpReq.Header.Set("Content-Type", contentType)
	g.applyAuth(httpReq)

	resp, err := g.httpClient.Do(httpReq)
	if err != nil {
		return ConvertResult{}, fmt.Errorf("gotenberg convert request failed: %s", scrubSecrets(err.Error(), g.basicPassword, g.apiToken))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		diag := scrubSecrets(string(snippet), g.basicPassword, g.apiToken)
		if diag == "" {
			return ConvertResult{}, fmt.Errorf("gotenberg convert returned HTTP %d", resp.StatusCode)
		}
		return ConvertResult{}, fmt.Errorf("gotenberg convert returned HTTP %d: %s", resp.StatusCode, diag)
	}

	pdfBytes, err := writeValidatedPDFStream(resp.Body, outputPath, g.maxPDFBytes)
	if err != nil {
		return ConvertResult{}, fmt.Errorf("gotenberg pdf output invalid: %w", err)
	}

	return ConvertResult{
		Backend:  backendGotenberg,
		PDFBytes: pdfBytes,
	}, nil
}

func (g *GotenbergConverter) applyAuth(req *http.Request) {
	if g.basicUser != "" || g.basicPassword != "" {
		req.SetBasicAuth(g.basicUser, g.basicPassword)
	}
	if g.apiToken != "" {
		req.Header.Set("Authorization", "Bearer "+g.apiToken)
	}
}

// =============================================================================
// Zero-Docker Local LibreOffice (soffice) Backend
// =============================================================================

// hardenedRegistryXCU enforces macro disabling and blocks untrusted external link
// fetching (SSRF / data exfiltration protection) for headless LibreOffice runs.
const hardenedRegistryXCU = `<?xml version="1.0" encoding="UTF-8"?>
<oor:items xmlns:oor="http://openoffice.org/2001/registry" xmlns:xs="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">
  <item oor:path="/org.openoffice.Office.Common/Security/Scripting">
    <prop oor:name="DisableMacrosExecution" oor:op="fuse"><value>true</value></prop>
  </item>
  <item oor:path="/org.openoffice.Office.Common/Security/Scripting">
    <prop oor:name="MacroSecurityLevel" oor:op="fuse"><value>3</value></prop>
  </item>
  <item oor:path="/org.openoffice.Office.Common/Security/Scripting">
    <prop oor:name="BlockUntrustedRefererLinks" oor:op="fuse"><value>true</value></prop>
  </item>
  <item oor:path="/org.openoffice.Office.Writer/Content/Update">
    <prop oor:name="Link" oor:op="fuse"><value>3</value></prop>
  </item>
  <item oor:path="/org.openoffice.Office.Calc/Content/Update">
    <prop oor:name="Link" oor:op="fuse"><value>3</value></prop>
  </item>
</oor:items>
`

// LocalSofficeConverter invokes local soffice/libreoffice directly with per-job
// isolated UserInstallation profiles, hardened security XCU, and process-group kill.
type LocalSofficeConverter struct {
	explicitBin string
	timeout     time.Duration
	maxPDFBytes int64
}

// NewLocalSofficeConverter constructs a zero-Docker LibreOffice converter.
func NewLocalSofficeConverter(explicitBin string, timeout time.Duration, maxPDFBytes int64) *LocalSofficeConverter {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if maxPDFBytes <= 0 {
		maxPDFBytes = defaultMaxPDFBytes
	}
	return &LocalSofficeConverter{
		explicitBin: strings.TrimSpace(explicitBin),
		timeout:     timeout,
		maxPDFBytes: maxPDFBytes,
	}
}

func (l *LocalSofficeConverter) resolveBinary() (string, error) {
	if l.explicitBin != "" {
		if path, err := exec.LookPath(l.explicitBin); err == nil {
			return path, nil
		}
		return "", fmt.Errorf("configured soffice binary %q not found", l.explicitBin)
	}
	for _, candidate := range []string{"soffice", "libreoffice"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path, nil
		}
	}
	if runtime.GOOS == "darwin" {
		macPath := "/Applications/LibreOffice.app/Contents/MacOS/soffice"
		if st, err := os.Stat(macPath); err == nil && !st.IsDir() {
			return macPath, nil
		}
	}
	return "", errors.New("neither soffice nor libreoffice found in PATH")
}

// writeHardenedLibreOfficeProfile creates profileDir/user/registrymodifications.xcu
// with macros disabled and external referer links blocked.
func writeHardenedLibreOfficeProfile(profileDir string) (string, error) {
	userDir := filepath.Join(profileDir, "user")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		return "", fmt.Errorf("create LibreOffice user profile dir: %w", err)
	}
	xcuPath := filepath.Join(userDir, "registrymodifications.xcu")
	if err := os.WriteFile(xcuPath, []byte(hardenedRegistryXCU), 0o600); err != nil {
		return "", fmt.Errorf("write registrymodifications.xcu: %w", err)
	}
	return xcuPath, nil
}

// buildSofficeArgs constructs isolated headless LibreOffice CLI arguments.
func buildSofficeArgs(profileDir, outDir, inputPath string) []string {
	absProfile, err := filepath.Abs(profileDir)
	if err != nil {
		absProfile = profileDir
	}
	profileURI := (&url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(absProfile),
	}).String()
	return []string{
		"--headless",
		"--nologo",
		"--nodefault",
		"--norestore",
		"--nolockcheck",
		"--invisible",
		"-env:UserInstallation=" + profileURI,
		"--convert-to", "pdf",
		"--outdir", outDir,
		inputPath,
	}
}

// sanitizedChildEnv strips all plugin/host secrets and provides minimal safe environment variables.
func sanitizedChildEnv(homeDir, tmpDir string) []string {
	env := []string{
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
		"TEMP=" + tmpDir,
		"TMP=" + tmpDir,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
	}
	for _, key := range []string{"PATH", "FONTCONFIG_PATH", "FONTCONFIG_FILE", "XDG_DATA_DIRS"} {
		if val := os.Getenv(key); val != "" {
			env = append(env, key+"="+val)
		}
	}
	return env
}

// ConvertToPDF converts req using an isolated headless LibreOffice invocation.
func (l *LocalSofficeConverter) ConvertToPDF(ctx context.Context, req ConvertRequest, outputPath string) (ConvertResult, error) {
	bin, err := l.resolveBinary()
	if err != nil {
		return ConvertResult{}, err
	}

	workDir, err := os.MkdirTemp("", "fdbase-office-soffice-*")
	if err != nil {
		return ConvertResult{}, fmt.Errorf("create soffice work dir: %w", err)
	}
	defer os.RemoveAll(workDir)

	profileDir := filepath.Join(workDir, "profile")
	outDir := filepath.Join(workDir, "out")
	if _, err := writeHardenedLibreOfficeProfile(profileDir); err != nil {
		return ConvertResult{}, err
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return ConvertResult{}, fmt.Errorf("create soffice out dir: %w", err)
	}

	// Copy/link input into workDir under a sanitized filename so soffice derives a predictable PDF name.
	safeInput := filepath.Join(workDir, sanitizeFilename(req.Filename, req.Ext))
	if err := copyFile(req.InputPath, safeInput); err != nil {
		return ConvertResult{}, fmt.Errorf("stage input for soffice: %w", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()

	args := buildSofficeArgs(profileDir, outDir, safeInput)
	env := sanitizedChildEnv(profileDir, workDir)
	output, err := runCommandWithGroupKill(runCtx, bin, args, env, workDir)
	if err != nil {
		diag := scrubSecrets(output)
		if diag != "" {
			return ConvertResult{}, fmt.Errorf("soffice conversion failed: %w (%s)", err, diag)
		}
		return ConvertResult{}, fmt.Errorf("soffice conversion failed: %w", err)
	}

	pdfPath, err := findGeneratedPDF(outDir)
	if err != nil {
		return ConvertResult{}, err
	}

	f, err := os.Open(pdfPath)
	if err != nil {
		return ConvertResult{}, fmt.Errorf("open soffice pdf output: %w", err)
	}
	defer f.Close()

	pdfBytes, err := writeValidatedPDFStream(f, outputPath, l.maxPDFBytes)
	if err != nil {
		return ConvertResult{}, fmt.Errorf("soffice pdf output invalid: %w", err)
	}

	return ConvertResult{
		Backend:  backendLocalSoffice,
		PDFBytes: pdfBytes,
	}, nil
}

// =============================================================================
// Zero-Docker Local Unoserver (unoconvert) Backend
// =============================================================================

// UnoserverConverter delegates conversions to a persistent local unoserver via unoconvert.
type UnoserverConverter struct {
	explicitBin string
	host        string
	port        int
	timeout     time.Duration
	maxPDFBytes int64
}

// NewUnoserverConverter builds a local unoconvert converter.
func NewUnoserverConverter(explicitBin, host string, port int, timeout time.Duration, maxPDFBytes int64) *UnoserverConverter {
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}
	if port <= 0 {
		port = 2003
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if maxPDFBytes <= 0 {
		maxPDFBytes = defaultMaxPDFBytes
	}
	return &UnoserverConverter{
		explicitBin: strings.TrimSpace(explicitBin),
		host:        strings.TrimSpace(host),
		port:        port,
		timeout:     timeout,
		maxPDFBytes: maxPDFBytes,
	}
}

func (u *UnoserverConverter) resolveBinary() (string, error) {
	if u.explicitBin != "" {
		if path, err := exec.LookPath(u.explicitBin); err == nil {
			return path, nil
		}
		return "", fmt.Errorf("configured unoconvert binary %q not found", u.explicitBin)
	}
	path, err := exec.LookPath("unoconvert")
	if err != nil {
		return "", errors.New("unoconvert binary not found in PATH")
	}
	return path, nil
}

// ConvertToPDF invokes unoconvert against the local unoserver daemon.
func (u *UnoserverConverter) ConvertToPDF(ctx context.Context, req ConvertRequest, outputPath string) (ConvertResult, error) {
	bin, err := u.resolveBinary()
	if err != nil {
		return ConvertResult{}, err
	}

	workDir, err := os.MkdirTemp("", "fdbase-office-unoserver-*")
	if err != nil {
		return ConvertResult{}, fmt.Errorf("create unoserver work dir: %w", err)
	}
	defer os.RemoveAll(workDir)

	stagedOut := filepath.Join(workDir, "output.pdf")
	runCtx, cancel := context.WithTimeout(ctx, u.timeout)
	defer cancel()

	args := []string{
		"--convert-to", "pdf",
		"--interface", u.host,
		"--port", strconv.Itoa(u.port),
		req.InputPath,
		stagedOut,
	}
	env := sanitizedChildEnv(workDir, workDir)
	output, err := runCommandWithGroupKill(runCtx, bin, args, env, workDir)
	if err != nil {
		diag := scrubSecrets(output)
		if diag != "" {
			return ConvertResult{}, fmt.Errorf("unoconvert failed: %w (%s)", err, diag)
		}
		return ConvertResult{}, fmt.Errorf("unoconvert failed: %w", err)
	}

	f, err := os.Open(stagedOut)
	if err != nil {
		return ConvertResult{}, fmt.Errorf("open unoconvert pdf output: %w", err)
	}
	defer f.Close()

	pdfBytes, err := writeValidatedPDFStream(f, outputPath, u.maxPDFBytes)
	if err != nil {
		return ConvertResult{}, fmt.Errorf("unoconvert pdf output invalid: %w", err)
	}

	return ConvertResult{
		Backend:  backendUnoserver,
		PDFBytes: pdfBytes,
	}, nil
}

// =============================================================================
// Shared Stream & File Helpers
// =============================================================================

func writeValidatedPDFStream(r io.Reader, outputPath string, maxBytes int64) (int64, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxPDFBytes
	}
	outFile, err := os.OpenFile(outputPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create output pdf file: %w", err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(outputPath)
		}
	}()

	header := make([]byte, 5)
	nHead, err := io.ReadFull(r, header)
	if err != nil {
		_ = outFile.Close()
		return 0, fmt.Errorf("pdf output truncated or empty (%d bytes): %w", nHead, err)
	}
	if !isPDFHeader(header) {
		_ = outFile.Close()
		return 0, errors.New("converter output does not start with %PDF- magic header")
	}
	if _, err := outFile.Write(header); err != nil {
		_ = outFile.Close()
		return 0, fmt.Errorf("write pdf header: %w", err)
	}

	remainingLimit := maxBytes - int64(nHead)
	nRest, err := io.Copy(outFile, io.LimitReader(r, remainingLimit+1))
	closeErr := outFile.Close()
	if err != nil {
		return 0, fmt.Errorf("stream pdf output: %w", err)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("close pdf output: %w", closeErr)
	}

	total := int64(nHead) + nRest
	if total > maxBytes {
		return 0, fmt.Errorf("converted PDF exceeds maximum size limit (%d bytes)", maxBytes)
	}
	cleanup = false
	return total, nil
}

func findGeneratedPDF(outDir string) (string, error) {
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return "", fmt.Errorf("read soffice out dir: %w", err)
	}
	for _, ent := range entries {
		if !ent.IsDir() && strings.HasSuffix(strings.ToLower(ent.Name()), ".pdf") {
			return filepath.Join(outDir, ent.Name()), nil
		}
	}
	return "", errors.New("soffice exited successfully but produced no PDF file")
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
