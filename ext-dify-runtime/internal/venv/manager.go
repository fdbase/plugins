// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package venv

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	DefaultDataDir            = "/var/lib/fdbase-dify"
	DefaultInstallTimeout     = 5 * time.Minute
	DefaultMaxPluginDiskBytes = 512 << 20 // 512 MiB per plugin venv
	DefaultMaxTotalDiskBytes  = 4 << 30   // 4 GiB total under DataDir
	EnvWheelhouseDir          = "FDBASE_DIFY_WHEELHOUSE_DIR"
	EnvPipMirrorURL           = "PIP_MIRROR_URL"
)

var (
	ErrPackageBlocked = errors.New("venv: dependency blocked by package policy")
	ErrQuotaExceeded  = errors.New("venv: disk quota exceeded")
)

// CommandExecutor abstracts subprocess execution for deterministic testing.
type CommandExecutor func(ctx context.Context, dir string, env []string, bin string, args ...string) ([]byte, error)

// Config configures the uv-based isolated Python 3.12 virtual environment manager.
type Config struct {
	UVBinary           string
	PythonBinary       string
	DataDir            string
	CacheDir           string
	WheelhouseDir      string // If non-empty, enforces air-gapped --offline --no-index --find-links
	PipMirrorURL       string
	HTTPProxy          string
	HTTPSProxy         string
	NoProxy            string
	InstallTimeout     time.Duration
	MaxPluginDiskBytes int64
	MaxTotalDiskBytes  int64
	AllowedPackages    []string // Optional allowlist of normalized PEP 503 package names
	BlockedPackages    []string // Optional denylist of normalized PEP 503 package names
	BlockURLDeps       bool     // Reject git+/http:// / https:// / file:// direct URL deps
	Executor           CommandExecutor
}

// Manager manages isolated per-plugin Python .venv directories via uv.
type Manager struct {
	cfg     Config
	allowed map[string]struct{}
	blocked map[string]struct{}
}

// NewManager creates a configured uv venv manager.
func NewManager(cfg Config) (*Manager, error) {
	if strings.TrimSpace(cfg.UVBinary) == "" {
		cfg.UVBinary = "uv"
	}
	if strings.TrimSpace(cfg.PythonBinary) == "" {
		cfg.PythonBinary = "python3.12"
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		cfg.DataDir = DefaultDataDir
	}
	if strings.TrimSpace(cfg.CacheDir) == "" {
		cfg.CacheDir = filepath.Join(cfg.DataDir, "uv-cache")
	}
	if strings.TrimSpace(cfg.WheelhouseDir) == "" {
		cfg.WheelhouseDir = strings.TrimSpace(os.Getenv(EnvWheelhouseDir))
	}
	if strings.TrimSpace(cfg.PipMirrorURL) == "" {
		cfg.PipMirrorURL = strings.TrimSpace(os.Getenv(EnvPipMirrorURL))
	}
	if cfg.InstallTimeout <= 0 {
		cfg.InstallTimeout = DefaultInstallTimeout
	}
	if cfg.MaxPluginDiskBytes <= 0 {
		cfg.MaxPluginDiskBytes = DefaultMaxPluginDiskBytes
	}
	if cfg.MaxTotalDiskBytes <= 0 {
		cfg.MaxTotalDiskBytes = DefaultMaxTotalDiskBytes
	}
	if cfg.Executor == nil {
		cfg.Executor = defaultExecCommand
	}

	m := &Manager{cfg: cfg}
	if len(cfg.AllowedPackages) > 0 {
		m.allowed = make(map[string]struct{}, len(cfg.AllowedPackages))
		for _, p := range cfg.AllowedPackages {
			if norm := normalizePkgName(p); norm != "" {
				m.allowed[norm] = struct{}{}
			}
		}
	}
	if len(cfg.BlockedPackages) > 0 {
		m.blocked = make(map[string]struct{}, len(cfg.BlockedPackages))
		for _, p := range cfg.BlockedPackages {
			if norm := normalizePkgName(p); norm != "" {
				m.blocked[norm] = struct{}{}
			}
		}
	}
	return m, nil
}

// IsOffline reports whether the manager is operating in air-gapped wheelhouse mode.
func (m *Manager) IsOffline() bool {
	return strings.TrimSpace(m.cfg.WheelhouseDir) != ""
}

// CacheDir returns the UID 10002-writable uv cache path.
func (m *Manager) CacheDir() string {
	return m.cfg.CacheDir
}

// VenvPythonPath returns the expected Python executable inside pluginDir/.venv.
func VenvPythonPath(pluginDir string) string {
	return filepath.Join(pluginDir, ".venv", "bin", "python")
}

// EnsureVenv validates dependency policies and disk quotas, then creates or syncs
// an isolated .venv inside pluginDir using uv (online or air-gapped offline).
func (m *Manager) EnsureVenv(ctx context.Context, pluginDir string) (string, error) {
	if strings.TrimSpace(pluginDir) == "" {
		return "", errors.New("venv: plugin directory is required")
	}
	absPluginDir, err := filepath.Abs(pluginDir)
	if err != nil {
		return "", fmt.Errorf("venv: resolve plugin dir: %w", err)
	}
	if err := os.MkdirAll(m.cfg.CacheDir, 0o750); err != nil {
		return "", fmt.Errorf("venv: create uv cache dir %q: %w", m.cfg.CacheDir, err)
	}

	if err := m.CheckDependencyPolicy(absPluginDir); err != nil {
		return "", err
	}

	if total, err := dirSizeBytes(m.cfg.DataDir); err == nil && total >= m.cfg.MaxTotalDiskBytes {
		return "", fmt.Errorf("%w: data dir %q uses %d bytes (limit %d)", ErrQuotaExceeded, m.cfg.DataDir, total, m.cfg.MaxTotalDiskBytes)
	}

	if m.IsOffline() {
		st, err := os.Stat(m.cfg.WheelhouseDir)
		if err != nil || !st.IsDir() {
			return "", fmt.Errorf("venv: offline wheelhouse dir %q is not accessible", m.cfg.WheelhouseDir)
		}
	}

	installCtx, cancel := context.WithTimeout(ctx, m.cfg.InstallTimeout)
	defer cancel()

	venvDir := filepath.Join(absPluginDir, ".venv")
	env := m.BuildUVEnv(venvDir)

	commands := m.PlanCommands(absPluginDir)
	for _, cmdArgs := range commands {
		out, err := m.cfg.Executor(installCtx, absPluginDir, env, m.cfg.UVBinary, cmdArgs...)
		if err != nil {
			return "", fmt.Errorf("venv: uv %s failed: %w (output: %s)", strings.Join(cmdArgs, " "), err, trimOutput(out))
		}
	}

	pluginBytes, err := dirSizeBytes(absPluginDir)
	if err == nil && pluginBytes > m.cfg.MaxPluginDiskBytes {
		_ = os.RemoveAll(venvDir)
		return "", fmt.Errorf("%w: plugin %q uses %d bytes exceeding limit %d", ErrQuotaExceeded, absPluginDir, pluginBytes, m.cfg.MaxPluginDiskBytes)
	}
	if total, err := dirSizeBytes(m.cfg.DataDir); err == nil && total > m.cfg.MaxTotalDiskBytes {
		_ = os.RemoveAll(venvDir)
		return "", fmt.Errorf("%w: total data dir size %d exceeds limit %d", ErrQuotaExceeded, total, m.cfg.MaxTotalDiskBytes)
	}

	return VenvPythonPath(absPluginDir), nil
}

// PlanCommands returns the ordered list of uv invocations required for pluginDir.
func (m *Manager) PlanCommands(pluginDir string) [][]string {
	hasPyproject := fileExists(filepath.Join(pluginDir, "pyproject.toml"))
	hasUVLock := fileExists(filepath.Join(pluginDir, "uv.lock"))
	hasReqTxt := fileExists(filepath.Join(pluginDir, "requirements.txt"))

	if hasPyproject {
		args := []string{"sync", "--no-dev"}
		if hasUVLock {
			args = append(args, "--frozen")
		}
		if m.IsOffline() {
			args = append(args, "--offline", "--no-index", "--find-links", m.cfg.WheelhouseDir)
		} else if m.cfg.PipMirrorURL != "" {
			args = append(args, "--default-index", m.cfg.PipMirrorURL)
		}
		return [][]string{args}
	}

	venvArgs := []string{"venv", ".venv", "--python", m.cfg.PythonBinary}
	if m.IsOffline() {
		venvArgs = append(venvArgs, "--offline")
	}
	cmds := [][]string{venvArgs}
	if hasReqTxt {
		pipArgs := []string{"pip", "install", "--python", VenvPythonPath(pluginDir), "-r", "requirements.txt"}
		if m.IsOffline() {
			pipArgs = append(pipArgs, "--offline", "--no-index", "--find-links", m.cfg.WheelhouseDir)
		} else if m.cfg.PipMirrorURL != "" {
			pipArgs = append(pipArgs, "--index-url", m.cfg.PipMirrorURL)
		}
		cmds = append(cmds, pipArgs)
	}
	return cmds
}

// BuildUVEnv constructs a minimal allowlisted environment for running uv.
func (m *Manager) BuildUVEnv(venvDir string) []string {
	allow := []string{"PATH", "LANG", "LC_ALL", "TMPDIR", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"}
	envMap := make(map[string]string, len(allow)+8)
	for _, k := range allow {
		if v, ok := os.LookupEnv(k); ok {
			envMap[k] = v
		}
	}
	envMap["HOME"] = m.cfg.DataDir
	envMap["UV_CACHE_DIR"] = m.cfg.CacheDir
	envMap["UV_PROJECT_ENVIRONMENT"] = venvDir
	envMap["UV_PYTHON_DOWNLOADS"] = "never"
	if m.IsOffline() {
		envMap["UV_OFFLINE"] = "1"
	} else {
		if m.cfg.HTTPProxy != "" {
			envMap["HTTP_PROXY"] = m.cfg.HTTPProxy
			envMap["http_proxy"] = m.cfg.HTTPProxy
		}
		if m.cfg.HTTPSProxy != "" {
			envMap["HTTPS_PROXY"] = m.cfg.HTTPSProxy
			envMap["https_proxy"] = m.cfg.HTTPSProxy
		}
		if m.cfg.NoProxy != "" {
			envMap["NO_PROXY"] = m.cfg.NoProxy
			envMap["no_proxy"] = m.cfg.NoProxy
		}
	}
	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// CheckDependencyPolicy validates declared Python dependencies against security
// directives, URL/VCS/local-path rules, and package allow/deny policies.
func (m *Manager) CheckDependencyPolicy(pluginDir string) error {
	strictSources := m.cfg.BlockURLDeps || m.IsOffline()
	deps, err := extractDeclaredDependencies(pluginDir, strictSources)
	if err != nil {
		return err
	}
	for _, rawDep := range deps {
		if strictSources && isForbiddenDirectSource(rawDep) {
			return fmt.Errorf("%w: direct URL/VCS/local-path dependency %q forbidden in offline/strict mode", ErrPackageBlocked, rawDep)
		}
		pkg := extractRequirementName(rawDep)
		if pkg == "" {
			if strictSources || len(m.allowed) > 0 || len(m.blocked) > 0 {
				return fmt.Errorf("%w: unparseable dependency specification %q", ErrPackageBlocked, rawDep)
			}
			continue
		}
		if _, denied := m.blocked[pkg]; denied {
			return fmt.Errorf("%w: package %q is explicitly denied", ErrPackageBlocked, pkg)
		}
		if len(m.allowed) > 0 {
			if _, ok := m.allowed[pkg]; !ok {
				return fmt.Errorf("%w: package %q is not in allowed package list", ErrPackageBlocked, pkg)
			}
		}
	}
	return nil
}

func isForbiddenDirectSource(rawDep string) bool {
	s := strings.TrimSpace(rawDep)
	lower := strings.ToLower(s)
	forbiddenTokens := []string{
		"git+",
		"hg+",
		"svn+",
		"bzr+",
		"http://",
		"https://",
		"file://",
		"ssh://",
		"ftp://",
		" @ ",
	}
	for _, tok := range forbiddenTokens {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	if strings.Contains(s, "@") {
		after := strings.TrimSpace(s[strings.IndexByte(s, '@')+1:])
		if after != "" {
			return true
		}
	}
	if strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, "/") || strings.Contains(s, "\\") {
		return true
	}
	return false
}

var (
	reqNameRe           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*`)
	uvDirectSourceKeyRe = regexp.MustCompile(`(?i)(?:^|[{,\s])(git|url|path|index)\s*=`)
)

func extractDeclaredDependencies(pluginDir string, strictSources bool) ([]string, error) {
	var deps []string
	reqPath := filepath.Join(pluginDir, "requirements.txt")
	if raw, err := os.ReadFile(reqPath); err == nil {
		reqDeps, err := parseRequirementsTxt(raw)
		if err != nil {
			return nil, err
		}
		deps = append(deps, reqDeps...)
	}

	pyPath := filepath.Join(pluginDir, "pyproject.toml")
	if raw, err := os.ReadFile(pyPath); err == nil {
		pyDeps, err := parsePyprojectDependencies(string(raw), strictSources)
		if err != nil {
			return nil, err
		}
		deps = append(deps, pyDeps...)
	}
	return deps, nil
}

func parseRequirementsTxt(raw []byte) ([]string, error) {
	var deps []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	var pending strings.Builder

	flushLine := func(line string) error {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			return nil
		}
		if idx := strings.Index(trimmed, " #"); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		if trimmed == "" {
			return nil
		}
		// Unconditionally reject pip CLI option flags (-r, -c, -e, --index-url, --extra-index-url, --find-links, etc.)
		// so untrusted .difypkg files cannot bypass allowlist/offline/mirror policies.
		if strings.HasPrefix(trimmed, "-") {
			return fmt.Errorf("%w: pip option flag %q is forbidden in requirements.txt", ErrPackageBlocked, trimmed)
		}
		deps = append(deps, trimmed)
		return nil
	}

	for sc.Scan() {
		rawLine := strings.TrimRight(sc.Text(), "\r")
		if strings.HasSuffix(rawLine, "\\") {
			pending.WriteString(strings.TrimSuffix(rawLine, "\\"))
			pending.WriteByte(' ')
			continue
		}
		if pending.Len() > 0 {
			pending.WriteString(rawLine)
			line := pending.String()
			pending.Reset()
			if err := flushLine(line); err != nil {
				return nil, err
			}
			continue
		}
		if err := flushLine(rawLine); err != nil {
			return nil, err
		}
	}
	if pending.Len() > 0 {
		if err := flushLine(pending.String()); err != nil {
			return nil, err
		}
	}
	return deps, sc.Err()
}

func parsePyprojectDependencies(content string, strictSources bool) ([]string, error) {
	var deps []string
	inDeps := false
	inUVSection := false

	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.Index(line, " #"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		lower := strings.ToLower(line)

		if strings.HasPrefix(line, "[") {
			inDeps = false
			inUVSection = strings.HasPrefix(lower, "[tool.uv.sources") || strings.HasPrefix(lower, "[[tool.uv.index")
			if strictSources && inUVSection {
				return nil, fmt.Errorf("%w: pyproject.toml section %q is forbidden in offline/strict mode", ErrPackageBlocked, line)
			}
			continue
		}

		if strictSources && (inUVSection || uvDirectSourceKeyRe.MatchString(line)) {
			if strings.Contains(lower, "tool.uv.sources") || strings.Contains(lower, "tool.uv.index") || uvDirectSourceKeyRe.MatchString(line) {
				return nil, fmt.Errorf("%w: direct source declaration %q in pyproject.toml is forbidden in offline/strict mode", ErrPackageBlocked, line)
			}
		}

		if !inDeps {
			if strings.HasPrefix(lower, "dependencies") && strings.Contains(line, "[") {
				inDeps = true
				rest := line[strings.Index(line, "[")+1:]
				if end := strings.Index(rest, "]"); end >= 0 {
					deps = append(deps, extractQuotedStrings(rest[:end])...)
					inDeps = false
				} else {
					deps = append(deps, extractQuotedStrings(rest)...)
				}
			}
			continue
		}
		if end := strings.Index(line, "]"); end >= 0 {
			deps = append(deps, extractQuotedStrings(line[:end])...)
			inDeps = false
			continue
		}
		deps = append(deps, extractQuotedStrings(line)...)
	}
	return deps, nil
}

func extractQuotedStrings(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		if s[i] == '"' || s[i] == '\'' {
			q := s[i]
			start := i + 1
			for j := start; j < len(s); j++ {
				if s[j] == q {
					if v := strings.TrimSpace(s[start:j]); v != "" {
						out = append(out, v)
					}
					i = j
					break
				}
			}
		}
	}
	return out
}

func extractRequirementName(spec string) string {
	s := strings.TrimSpace(spec)
	if idx := strings.IndexAny(s, ";@"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	match := reqNameRe.FindString(s)
	return normalizePkgName(match)
}

func normalizePkgName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.ReplaceAll(n, "_", "-")
	n = strings.ReplaceAll(n, ".", "-")
	for strings.Contains(n, "--") {
		n = strings.ReplaceAll(n, "--", "-")
	}
	return strings.Trim(n, "-")
}

func dirSizeBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func defaultExecCommand(ctx context.Context, dir string, env []string, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	return cmd.CombinedOutput()
}

func trimOutput(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 512 {
		return s[:512] + "..."
	}
	return s
}
