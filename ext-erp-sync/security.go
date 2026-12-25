package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	sqlIdentRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.]*$`)
	sqlSegRe   = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

	// Redact URI embedded credentials (e.g. postgres://user:pass@host) and key=value secrets
	// including prefixed keys like access_token, refresh_token, client_secret, app_secret, sessionid.
	uriCredsRe   = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]+:)([^@\s]+)(@)`)
	kvSecretRe   = regexp.MustCompile(`(?i)\b([a-z0-9_-]*(?:password|passwd|secret|token|api_key|apikey|dsn|authorization|sessionid))\s*[:=]\s*([^\s,;'"&]+)`)
	bearerAuthRe = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
)

// Forbidden cloud metadata hostnames and IPs (AWS, GCP, Azure, Alibaba Cloud).
var blockedMetadataHosts = map[string]bool{
	"metadata.google.internal": true,
	"metadata.goog":            true,
	"metadata":                 true,
	"instance-data":            true,
	"169.254.169.254":          true,
	"169.254.170.2":            true,
	"100.100.100.200":          true,
	"fd00:ec2::254":            true,
}

// Forbidden SQL DDL/DML keywords in read-only view/column identifiers or expressions.
var forbiddenSQLKeywords = map[string]bool{
	"INSERT":   true,
	"UPDATE":   true,
	"DELETE":   true,
	"DROP":     true,
	"ALTER":    true,
	"TRUNCATE": true,
	"CREATE":   true,
	"GRANT":    true,
	"REVOKE":   true,
	"EXEC":     true,
	"EXECUTE":  true,
	"COPY":     true,
	"MERGE":    true,
	"REPLACE":  true,
	"CALL":     true,
	"UNION":    true,
	"SELECT":   true,
}

// URLSecurityOptions controls SSRF checks. AllowTestLoopback MUST remain false in production.
type URLSecurityOptions struct {
	AllowTestLoopback bool
}

// ValidateEndpointURL enforces strict SSRF, scheme, metadata IP, and raw IP literal protections.
func ValidateEndpointURL(adapterKind, rawURL string, opts URLSecurityOptions) error {
	trimmed := strings.TrimSpace(rawURL)
	kind := strings.TrimSpace(strings.ToLower(adapterKind))

	if kind == AdapterStructuredPayload || kind == AdapterMySQLCSVBridge {
		if trimmed == "" {
			return nil
		}
	}
	if kind == AdapterPostgresReadOnly {
		// Postgres uses DSN rather than HTTP endpoint_url; if endpoint_url is supplied, validate it anyway.
		if trimmed == "" {
			return nil
		}
	}

	if trimmed == "" {
		return fmt.Errorf("%w: endpoint_url is required for %s", ErrInvalidInput, kind)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: invalid endpoint_url: %v", ErrInvalidInput, err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme == "file" || scheme == "ftp" || scheme == "gopher" || scheme == "javascript" || scheme == "data" {
		return fmt.Errorf("%w: forbidden URL scheme %q", ErrSecurityBlocked, scheme)
	}
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("%w: unsupported URL scheme %q", ErrSecurityBlocked, scheme)
	}

	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return fmt.Errorf("%w: endpoint_url missing host", ErrInvalidInput)
	}
	if blockedMetadataHosts[host] {
		return fmt.Errorf("%w: cloud metadata host %q is blocked", ErrSecurityBlocked, host)
	}
	if strings.HasSuffix(host, ".internal") && strings.Contains(host, "metadata") {
		return fmt.Errorf("%w: metadata host %q is blocked", ErrSecurityBlocked, host)
	}

	// Parse IP literal if host is an IP address.
	if addr, err := netip.ParseAddr(host); err == nil {
		if isMetadataOrLinkLocalAddr(addr) {
			return fmt.Errorf("%w: metadata/link-local IP %q is blocked", ErrSecurityBlocked, host)
		}
		if kind == AdapterKingdeeK3Cloud || kind == AdapterYonyouYonSuite {
			if !(opts.AllowTestLoopback && addr.IsLoopback()) {
				return fmt.Errorf("%w: raw IP literal %q is forbidden for public ERP API %s", ErrSecurityBlocked, host, kind)
			}
		} else if !opts.AllowTestLoopback && (addr.IsLoopback() || addr.IsUnspecified()) {
			return fmt.Errorf("%w: loopback/unspecified IP %q is blocked", ErrSecurityBlocked, host)
		}
	} else {
		// Hostname checks.
		if host == "localhost" || strings.HasSuffix(host, ".localhost") {
			if !opts.AllowTestLoopback {
				return fmt.Errorf("%w: localhost endpoint is blocked", ErrSecurityBlocked)
			}
		}
	}

	// Public cloud ERP endpoints MUST use HTTPS (except controlled unit test loopback server).
	if (kind == AdapterKingdeeK3Cloud || kind == AdapterYonyouYonSuite) && scheme != "https" {
		isLoopbackHost := host == "127.0.0.1" || host == "::1" || host == "localhost"
		if !(opts.AllowTestLoopback && isLoopbackHost) {
			return fmt.Errorf("%w: %s requires https:// endpoint", ErrSecurityBlocked, kind)
		}
	}

	return nil
}

// ValidatePostgresDSN validates a read-only PostgreSQL DSN against SSRF/metadata hosts,
// localhost/loopback bypasses, multi-host lists, and libpq ?host=/?hostaddr= overrides.
// Uses pgx.ParseConfig directly so there is zero parser differential with pgx.ConnectConfig.
func ValidatePostgresDSN(dsn string, opts URLSecurityOptions) error {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return fmt.Errorf("%w: postgres_readonly requires a DSN", ErrInvalidInput)
	}
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "postgres://") && !strings.HasPrefix(lower, "postgresql://") {
		return fmt.Errorf("%w: postgres DSN must use postgres:// or postgresql:// scheme", ErrSecurityBlocked)
	}

	// Inspect raw query string parameters directly (even when authority contains multi-host IPv6).
	if qIdx := strings.IndexByte(trimmed, '?'); qIdx >= 0 {
		rawQuery := trimmed[qIdx+1:]
		if fragIdx := strings.IndexByte(rawQuery, '#'); fragIdx >= 0 {
			rawQuery = rawQuery[:fragIdx]
		}
		q, err := url.ParseQuery(rawQuery)
		if err != nil {
			return fmt.Errorf("%w: malformed postgres DSN query", ErrInvalidInput)
		}
		for k, vals := range q {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "host" || lk == "hostaddr" {
				for _, rawVal := range vals {
					for _, part := range strings.Split(rawVal, ",") {
						if err := validatePostgresHostEntry(part, opts); err != nil {
							return err
						}
					}
				}
			}
			// Prevent local filesystem probing via libpq file parameters.
			if lk == "passfile" || lk == "service" || lk == "servicefile" || lk == "sslkey" || lk == "sslcert" || lk == "sslrootcert" {
				return fmt.Errorf("%w: postgres DSN parameter %q is blocked", ErrSecurityBlocked, k)
			}
		}
	}

	// Inspect raw authority host list before pgx.ParseConfig (handles comma-separated multi-host & IPv6 literals).
	if schemeIdx := strings.Index(trimmed, "://"); schemeIdx >= 0 {
		rest := trimmed[schemeIdx+3:]
		if end := strings.IndexAny(rest, "/?#"); end >= 0 {
			rest = rest[:end]
		}
		if at := strings.LastIndexByte(rest, '@'); at >= 0 {
			rest = rest[at+1:]
		}
		if strings.TrimSpace(rest) != "" {
			for _, entry := range strings.Split(rest, ",") {
				if err := validatePostgresHostEntry(entry, opts); err != nil {
					return err
				}
			}
		}
	}

	// Parse with pgx.ParseConfig (the exact parser used by pgx.ConnectConfig) to catch all
	// libpq multi-host, bracketed IPv6, and fallback hosts with zero parser differential.
	cfg, err := pgx.ParseConfig(trimmed)
	if err != nil {
		return fmt.Errorf("%w: malformed postgres DSN", ErrInvalidInput)
	}
	if err := validatePostgresHostEntry(cfg.Host, opts); err != nil {
		return err
	}
	for _, fb := range cfg.Fallbacks {
		if fb != nil && strings.TrimSpace(fb.Host) != "" {
			if err := validatePostgresHostEntry(fb.Host, opts); err != nil {
				return err
			}
		}
	}
	return nil
}

func validatePostgresHostEntry(entry string, opts URLSecurityOptions) error {
	raw := strings.TrimSpace(entry)
	if raw == "" {
		return fmt.Errorf("%w: postgres DSN contains empty host", ErrInvalidInput)
	}
	// Block Unix domain socket paths (e.g. ?host=/var/run/postgresql or /tmp).
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "@") {
		return fmt.Errorf("%w: postgres DSN unix socket host %q is blocked", ErrSecurityBlocked, raw)
	}
	host := raw
	if strings.HasPrefix(raw, "[") {
		// Bracketed IPv6 literal with optional :port.
		if end := strings.IndexByte(raw, ']'); end > 0 {
			host = raw[1:end]
		}
	} else if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return fmt.Errorf("%w: postgres DSN missing host", ErrInvalidInput)
	}
	if blockedMetadataHosts[host] {
		return fmt.Errorf("%w: postgres DSN targets blocked metadata host %q", ErrSecurityBlocked, host)
	}
	if strings.HasSuffix(host, ".internal") && strings.Contains(host, "metadata") {
		return fmt.Errorf("%w: postgres DSN targets blocked metadata host %q", ErrSecurityBlocked, host)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		if !opts.AllowTestLoopback {
			return fmt.Errorf("%w: postgres DSN targeting localhost is blocked", ErrSecurityBlocked)
		}
		return nil
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if isMetadataOrLinkLocalAddr(addr) {
			return fmt.Errorf("%w: postgres DSN targets blocked metadata/link-local IP", ErrSecurityBlocked)
		}
		if addr.IsUnspecified() {
			return fmt.Errorf("%w: postgres DSN targets unspecified IP", ErrSecurityBlocked)
		}
		if addr.IsLoopback() && !opts.AllowTestLoopback {
			return fmt.Errorf("%w: postgres DSN targeting loopback is blocked by default", ErrSecurityBlocked)
		}
	}
	return nil
}

// ValidateSQLIdentifier strictly validates a PostgreSQL table/view/column identifier.
// Enforces ^[a-zA-Z_][a-zA-Z0-9_.]*$ and rejects any DDL/DML keywords, semicolons, quotes, or comments.
func ValidateSQLIdentifier(ident string) error {
	s := strings.TrimSpace(ident)
	if s == "" || len(s) > 128 {
		return fmt.Errorf("%w: SQL identifier must be 1..128 characters", ErrSQLUnsafe)
	}
	if strings.ContainsAny(s, ";'\"`\\() \t\r\n") || strings.Contains(s, "--") || strings.Contains(s, "/*") || strings.Contains(s, "*/") {
		return fmt.Errorf("%w: SQL identifier %q contains forbidden characters", ErrSQLUnsafe, ident)
	}
	if !sqlIdentRe.MatchString(s) {
		return fmt.Errorf("%w: SQL identifier %q violates ^[a-zA-Z_][a-zA-Z0-9_.]*$", ErrSQLUnsafe, ident)
	}
	segments := strings.Split(s, ".")
	if len(segments) > 2 {
		return fmt.Errorf("%w: SQL identifier %q has too many qualifiers", ErrSQLUnsafe, ident)
	}
	for _, seg := range segments {
		if !sqlSegRe.MatchString(seg) {
			return fmt.Errorf("%w: SQL identifier segment %q is invalid", ErrSQLUnsafe, seg)
		}
		if forbiddenSQLKeywords[strings.ToUpper(seg)] {
			return fmt.Errorf("%w: forbidden SQL keyword %q in identifier", ErrSQLUnsafe, seg)
		}
	}
	return nil
}

// ValidateReadOnlySQLConfig verifies view/table, cursor column, and mapped column identifiers
// contain zero DDL/DML tokens, zero semicolons, and strictly conform to safe SQL identifiers.
func ValidateReadOnlySQLConfig(sourceView, cursorCol string, fieldMapping map[string]string) error {
	if err := checkNoDDLDMLTokens(sourceView); err != nil {
		return err
	}
	if err := ValidateSQLIdentifier(sourceView); err != nil {
		return fmt.Errorf("source_view_or_form: %w", err)
	}
	if err := checkNoDDLDMLTokens(cursorCol); err != nil {
		return err
	}
	if err := ValidateSQLIdentifier(cursorCol); err != nil {
		return fmt.Errorf("cursor_field: %w", err)
	}
	for canonical, col := range fieldMapping {
		if strings.TrimSpace(col) == "" {
			continue
		}
		if err := checkNoDDLDMLTokens(col); err != nil {
			return fmt.Errorf("field_mapping[%s]: %w", canonical, err)
		}
		if err := ValidateSQLIdentifier(col); err != nil {
			return fmt.Errorf("field_mapping[%s]: %w", canonical, err)
		}
	}
	return nil
}

func checkNoDDLDMLTokens(raw string) error {
	if strings.Contains(raw, ";") || strings.Contains(raw, "--") || strings.Contains(raw, "/*") {
		return fmt.Errorf("%w: semicolon or SQL comment rejected", ErrSQLUnsafe)
	}
	upper := strings.ToUpper(raw)
	tokens := strings.FieldsFunc(upper, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_')
	})
	for _, tok := range tokens {
		if forbiddenSQLKeywords[tok] {
			return fmt.Errorf("%w: forbidden DDL/DML keyword %q rejected", ErrSQLUnsafe, tok)
		}
	}
	return nil
}

func isMetadataOrLinkLocalAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	// AWS/Alibaba metadata exact IPs.
	if addr == netip.MustParseAddr("169.254.169.254") ||
		addr == netip.MustParseAddr("169.254.170.2") ||
		addr == netip.MustParseAddr("100.100.100.200") ||
		addr == netip.MustParseAddr("fd00:ec2::254") {
		return true
	}
	return false
}

// NewSafeHTTPClient builds an outbound HTTP client that blocks DNS-rebinding SSRF,
// cloud metadata IPs, and unsafe HTTP redirects.
func NewSafeHTTPClient(adapterKind string, timeout time.Duration, opts URLSecurityOptions) *http.Client {
	if timeout <= 0 {
		timeout = time.Duration(DefaultTimeoutSeconds) * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("%w: no IP addresses resolved for %s", ErrSecurityBlocked, host)
			}
			var safeIP netip.Addr
			for _, ip := range ips {
				ip = ip.Unmap()
				if isMetadataOrLinkLocalAddr(ip) {
					return nil, fmt.Errorf("%w: resolved IP %s is a blocked metadata/link-local address", ErrSecurityBlocked, ip.String())
				}
				if !opts.AllowTestLoopback && (ip.IsLoopback() || ip.IsPrivate()) {
					return nil, fmt.Errorf("%w: resolved IP %s is a blocked private/loopback address", ErrSecurityBlocked, ip.String())
				}
				if !safeIP.IsValid() {
					safeIP = ip
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return fmt.Errorf("%w: too many redirects", ErrSecurityBlocked)
			}
			return ValidateEndpointURL(adapterKind, req.URL.String(), opts)
		},
	}
}

// ScrubSecrets removes explicit secrets, URI passwords, Bearer tokens, and key=value secrets from logs/errors.
func ScrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		}
	}
	out = uriCredsRe.ReplaceAllString(out, "${1}[REDACTED]${3}")
	out = bearerAuthRe.ReplaceAllString(out, "Bearer [REDACTED]")
	out = kvSecretRe.ReplaceAllString(out, "${1}=[REDACTED]")
	return out
}

// MaskSecret returns a safe non-reversible display mask for UI/API responses.
func MaskSecret(secret string) string {
	s := strings.TrimSpace(secret)
	if s == "" {
		return ""
	}
	if len(s) <= 4 {
		return "****"
	}
	return "****" + s[len(s)-4:]
}

// SanitizeFilterLiteral removes single quotes and control chars when formatting ERP filter strings.
func SanitizeFilterLiteral(val string) string {
	s := strings.TrimSpace(val)
	s = strings.ReplaceAll(s, "'", "")
	s = strings.ReplaceAll(s, "\"", "")
	s = strings.ReplaceAll(s, ";", "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return s
}
