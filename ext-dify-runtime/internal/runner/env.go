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
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var validEntrypointRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)*$`)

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
	HTTPProxy  string
	HTTPSProxy string
	NoProxy    string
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

	if p := strings.TrimSpace(proxy.HTTPProxy); p != "" {
		envMap["HTTP_PROXY"] = p
		envMap["http_proxy"] = p
	}
	if p := strings.TrimSpace(proxy.HTTPSProxy); p != "" {
		envMap["HTTPS_PROXY"] = p
		envMap["https_proxy"] = p
	}
	if np := strings.TrimSpace(proxy.NoProxy); np != "" {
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
