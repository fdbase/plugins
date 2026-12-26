// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.
//
// NOTICE (Apache-2.0 Section 4(b)):
// This file adapts the minimal subprocess environment allowlist pattern from
// langgenius/dify-plugin-daemon (internal/core/local_runtime/subprocess.go,
// Copyright 2025 LangGenius, Inc., Apache-2.0), modified by Ningbo Xinghe Chuangzhi
// Technology Co., Ltd. for FDBase UID 10002 isolation, mandatory netsec SSRF
// proxy injection, and .master.key path protection.

package runner

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	validEntrypointRe     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)*$`)
	ErrInvalidProxyConfig = errors.New("runner: invalid or missing netsec proxy configuration")
)

var forbiddenNoProxyHosts = map[string]struct{}{
	"*":                        {},
	"169.254.169.254":          {},
	"169.254.0.0/16":           {},
	"metadata.google.internal": {},
	"metadata.goog":            {},
	"instance-data":            {},
	"fd00:ec2::254":            {},
	"100.100.100.200":          {},
}

// ValidateEntrypoint verifies that a Python -m entrypoint is a clean dotted identifier.
func ValidateEntrypoint(entry string) error {
	ep := strings.TrimSpace(entry)
	if ep == "" {
		return errors.New("runner: entrypoint is empty")
	}
	if len(ep) > 128 || !validEntrypointRe.MatchString(ep) {
		return fmt.Errorf("runner: invalid python entrypoint %q", entry)
	}
	return nil
}

// ProxyConfig binds plugin subprocess outbound HTTP/HTTPS traffic to the host
// FDBase netsec SSRF proxy.
type ProxyConfig struct {
	HTTPProxy    string
	HTTPSProxy   string
	NoProxy      string
	RequireProxy bool
}

// Validate checks that proxy URLs and NO_PROXY entries are well-formed and safe.
// When RequireProxy is true, both HTTPProxy and HTTPSProxy must be configured.
func (p ProxyConfig) Validate() error {
	return ValidateProxyConfig(p)
}

// ValidateProxyConfig validates proxy URLs and fail-closed requirements.
func ValidateProxyConfig(cfg ProxyConfig) error {
	httpP := strings.TrimSpace(cfg.HTTPProxy)
	httpsP := strings.TrimSpace(cfg.HTTPSProxy)
	if cfg.RequireProxy {
		if httpP == "" || httpsP == "" {
			return fmt.Errorf("%w: both HTTP_PROXY and HTTPS_PROXY are required when fail-closed proxy enforcement is enabled", ErrInvalidProxyConfig)
		}
	}
	if httpP != "" {
		if err := validateProxyURL("HTTP_PROXY", httpP); err != nil {
			return err
		}
	}
	if httpsP != "" {
		if err := validateProxyURL("HTTPS_PROXY", httpsP); err != nil {
			return err
		}
	}
	if np := strings.TrimSpace(cfg.NoProxy); np != "" {
		if err := validateNoProxy(np); err != nil {
			return err
		}
	}
	return nil
}

func validateProxyURL(field, raw string) error {
	if strings.ContainsAny(raw, "\r\n\x00 \t") {
		return fmt.Errorf("%w: %s contains invalid whitespace or control characters", ErrInvalidProxyConfig, field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: parse %s: %v", ErrInvalidProxyConfig, field, err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("%w: %s unsupported scheme %q", ErrInvalidProxyConfig, field, u.Scheme)
	}
	if u.Host == "" || strings.TrimSpace(u.Hostname()) == "" {
		return fmt.Errorf("%w: %s missing host", ErrInvalidProxyConfig, field)
	}
	return nil
}

func validateNoProxy(raw string) error {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return fmt.Errorf("%w: NO_PROXY contains control characters", ErrInvalidProxyConfig)
	}
	for _, part := range strings.Split(raw, ",") {
		entry := strings.ToLower(strings.TrimSpace(part))
		if entry == "" {
			continue
		}
		if strings.ContainsAny(entry, " \t") {
			return fmt.Errorf("%w: NO_PROXY entry %q contains whitespace", ErrInvalidProxyConfig, entry)
		}
		hostOnly := entry
		if h, _, ok := strings.Cut(entry, ":"); ok && !strings.HasPrefix(entry, "[") {
			hostOnly = h
		}
		hostOnly = strings.Trim(hostOnly, "[]")
		if _, blocked := forbiddenNoProxyHosts[entry]; blocked {
			return fmt.Errorf("%w: NO_PROXY entry %q is forbidden", ErrInvalidProxyConfig, entry)
		}
		if _, blocked := forbiddenNoProxyHosts[hostOnly]; blocked {
			return fmt.Errorf("%w: NO_PROXY host %q is forbidden", ErrInvalidProxyConfig, hostOnly)
		}
		if strings.HasPrefix(hostOnly, "169.254.") {
			return fmt.Errorf("%w: NO_PROXY link-local metadata entry %q is forbidden", ErrInvalidProxyConfig, entry)
		}
	}
	return nil
}

func sanitizeNoProxy(raw string) string {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return ""
	}
	var safe []string
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if err := validateNoProxy(entry); err != nil {
			continue
		}
		safe = append(safe, entry)
	}
	return strings.Join(safe, ",")
}

// pluginEnvAllowlist enumerates the only host environment variables that a
// Python plugin subprocess is permitted to inherit. Sensitive host variables
// (FDBASE_*, DATABASE_URL, MASTER_KEY, API tokens, cloud credentials) are
// strictly excluded.
var pluginEnvAllowlist = []string{
	"PATH",
	"HOME",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"TMPDIR",
	"TEMP",
	"TMP",
	"TZ",
	"TIKTOKEN_CACHE_DIR",
	"SSL_CERT_FILE",
	"REQUESTS_CA_BUNDLE",
}

// BuildSubprocessEnv builds a deterministic, minimal environment slice for a
// Python plugin subprocess. Extra controlled variables may be supplied via
// extra, except forbidden secret-like keys which are silently dropped.
func BuildSubprocessEnv(proxy ProxyConfig, extra map[string]string) []string {
	envMap := make(map[string]string, len(pluginEnvAllowlist)+len(extra)+10)
	for _, key := range pluginEnvAllowlist {
		if val, ok := os.LookupEnv(key); ok {
			envMap[key] = val
		}
	}

	for k, v := range extra {
		upper := strings.ToUpper(strings.TrimSpace(k))
		if upper == "" || isForbiddenEnvKey(upper) {
			continue
		}
		envMap[k] = v
	}

	if p := strings.TrimSpace(proxy.HTTPProxy); p != "" && validateProxyURL("HTTP_PROXY", p) == nil {
		envMap["HTTP_PROXY"] = p
		envMap["http_proxy"] = p
	}
	if p := strings.TrimSpace(proxy.HTTPSProxy); p != "" && validateProxyURL("HTTPS_PROXY", p) == nil {
		envMap["HTTPS_PROXY"] = p
		envMap["https_proxy"] = p
	}
	if np := sanitizeNoProxy(proxy.NoProxy); np != "" {
		envMap["NO_PROXY"] = np
		envMap["no_proxy"] = np
	}

	envMap["INSTALL_METHOD"] = "local"
	envMap["PYTHONUNBUFFERED"] = "1"
	envMap["PYTHONDONTWRITEBYTECODE"] = "1"

	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	slices.Sort(env)
	return env
}

func isForbiddenEnvKey(upper string) bool {
	// Block proxy override keys from untrusted extra env (only ProxyConfig controls egress proxies)
	// and dynamic linker / Python interpreter / OpenSSL hijacking variables.
	forbiddenExact := map[string]struct{}{
		"HTTP_PROXY":         {},
		"HTTPS_PROXY":        {},
		"ALL_PROXY":          {},
		"NO_PROXY":           {},
		"FTP_PROXY":          {},
		"SOCKS_PROXY":        {},
		"OPENSSL_CONF":       {},
		"OPENSSL_ENGINES":    {},
		"SSL_CERT_FILE":      {},
		"SSL_CERT_DIR":       {},
		"REQUESTS_CA_BUNDLE": {},
		"CURL_CA_BUNDLE":     {},
		"GCONV_PATH":         {},
		"BASH_ENV":           {},
		"ENV":                {},
		"NODE_OPTIONS":       {},
	}
	if _, blocked := forbiddenExact[upper]; blocked {
		return true
	}

	forbiddenPrefixes := []string{
		"FDBASE_",
		"DATABASE_",
		"PG",
		"AWS_",
		"GCP_",
		"AZURE_",
		"OPENAI_",
		"ANTHROPIC_",
		"GEMINI_",
		"DIFY_INNER_",
		"PYTHON",
		"LD_",
		"DYLD_",
	}
	for _, p := range forbiddenPrefixes {
		if strings.HasPrefix(upper, p) {
			return true
		}
	}
	forbiddenSubstrings := []string{
		"MASTER_KEY",
		"SECRET",
		"PASSWORD",
		"PRIVATE_KEY",
		"TOKEN",
		"API_KEY",
		"_PROXY",
	}
	for _, sub := range forbiddenSubstrings {
		if strings.Contains(upper, sub) {
			return true
		}
	}
	return false
}

// ValidateSafeWorkingDir ensures the plugin working directory does not reference
// FDBase control-plane key material such as .master.key.
func ValidateSafeWorkingDir(workDir string) error {
	clean := filepath.Clean(strings.TrimSpace(workDir))
	if clean == "" || clean == "." {
		return errors.New("runner: working directory is required")
	}
	lower := strings.ToLower(clean)
	if strings.Contains(lower, ".master.key") {
		return fmt.Errorf("runner: forbidden working directory referencing .master.key: %q", workDir)
	}
	if _, err := os.Stat(filepath.Join(clean, ".master.key")); err == nil {
		return fmt.Errorf("runner: working directory %q contains forbidden .master.key", workDir)
	}
	return nil
}
