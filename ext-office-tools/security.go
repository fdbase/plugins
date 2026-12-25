package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultMaxArchiveBytes      int64   = 20 << 20 // 20 MiB compressed input
	defaultMaxUncompressedBytes int64   = 50 << 20 // 50 MiB total decompressed
	defaultMaxEntryBytes        int64   = 10 << 20 // 10 MiB single entry
	defaultMaxZipEntries        int     = 1000
	defaultMaxCompressionRatio  float64 = 100.0
	defaultMinRatioCheckBytes   int64   = 4096 // check ratio once entry >= 4 KiB
	defaultVFSHTTPTimeout               = 30 * time.Second
)

var (
	// ErrZipBomb signals an archive rejected by Zip-Bomb or Zip-Slip guardrails.
	ErrZipBomb = errors.New("ooxml archive rejected by zip-bomb guardrail")
	// ErrUnsafeXML signals malformed XML or forbidden DTD/ENTITY directives.
	ErrUnsafeXML = errors.New("ooxml xml failed safety validation")

	reAuthSecret  = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	reQuerySecret = regexp.MustCompile(`(?i)([?&](?:token|access_token|secret|key|sig|signature|ticket)=)[^&\s"'<>]+`)
	reURLUserInfo = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)
	awsMetaV6     = netip.MustParseAddr("fd00:ec2::254")
)

// ZipLimits defines Zip-Bomb guardrails applied to every OOXML archive read.
type ZipLimits struct {
	MaxArchiveBytes           int64
	MaxEntries                int
	MaxEntryBytes             int64
	MaxTotalUncompressedBytes int64
	MaxCompressionRatio       float64
	MinRatioCheckBytes        int64
}

// DefaultZipLimits returns conservative Zip-Bomb guardrails for OOXML processing.
func DefaultZipLimits() ZipLimits {
	return ZipLimits{
		MaxArchiveBytes:           defaultMaxArchiveBytes,
		MaxEntries:                defaultMaxZipEntries,
		MaxEntryBytes:             defaultMaxEntryBytes,
		MaxTotalUncompressedBytes: defaultMaxUncompressedBytes,
		MaxCompressionRatio:       defaultMaxCompressionRatio,
		MinRatioCheckBytes:        defaultMinRatioCheckBytes,
	}
}

func (l ZipLimits) normalized() ZipLimits {
	d := DefaultZipLimits()
	if l.MaxArchiveBytes <= 0 {
		l.MaxArchiveBytes = d.MaxArchiveBytes
	}
	if l.MaxEntries <= 0 {
		l.MaxEntries = d.MaxEntries
	}
	if l.MaxEntryBytes <= 0 {
		l.MaxEntryBytes = d.MaxEntryBytes
	}
	if l.MaxTotalUncompressedBytes <= 0 {
		l.MaxTotalUncompressedBytes = d.MaxTotalUncompressedBytes
	}
	if l.MaxCompressionRatio <= 0 {
		l.MaxCompressionRatio = d.MaxCompressionRatio
	}
	if l.MinRatioCheckBytes <= 0 {
		l.MinRatioCheckBytes = d.MinRatioCheckBytes
	}
	return l
}

// SafeZipArchive holds a fully validated, decompressed OOXML archive in memory.
type SafeZipArchive struct {
	Order   []string
	Files   map[string][]byte
	Methods map[string]uint16
}

// OpenSafeZip validates and unpacks an OOXML ZIP archive with strict Zip-Bomb and Zip-Slip checks.
func OpenSafeZip(raw []byte, limits ZipLimits) (*SafeZipArchive, error) {
	limits = limits.normalized()
	if len(raw) == 0 {
		return nil, errors.New("empty archive payload")
	}
	if int64(len(raw)) > limits.MaxArchiveBytes {
		return nil, fmt.Errorf("%w: archive size %d exceeds max %d bytes", ErrZipBomb, len(raw), limits.MaxArchiveBytes)
	}

	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("invalid zip archive: %w", err)
	}
	if len(zr.File) == 0 {
		return nil, errors.New("zip archive contains no entries")
	}
	if len(zr.File) > limits.MaxEntries {
		return nil, fmt.Errorf("%w: entry count %d exceeds max %d", ErrZipBomb, len(zr.File), limits.MaxEntries)
	}

	arch := &SafeZipArchive{
		Order:   make([]string, 0, len(zr.File)),
		Files:   make(map[string][]byte, len(zr.File)),
		Methods: make(map[string]uint16, len(zr.File)),
	}

	var totalUncompressed int64
	for _, f := range zr.File {
		name, err := validateZipEntryName(f.Name)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrZipBomb, err)
		}
		if _, dup := arch.Files[name]; dup {
			return nil, fmt.Errorf("%w: duplicate entry %q", ErrZipBomb, name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.UncompressedSize64 > uint64(limits.MaxEntryBytes) {
			return nil, fmt.Errorf("%w: entry %q declared uncompressed size %d exceeds limit %d", ErrZipBomb, name, f.UncompressedSize64, limits.MaxEntryBytes)
		}

		remainingTotal := limits.MaxTotalUncompressedBytes - totalUncompressed
		if remainingTotal < 0 {
			return nil, fmt.Errorf("%w: total uncompressed size exceeds limit %d", ErrZipBomb, limits.MaxTotalUncompressedBytes)
		}
		readCap := limits.MaxEntryBytes
		if remainingTotal < readCap {
			readCap = remainingTotal
		}

		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("open zip entry %q: %w", name, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, readCap+1))
		closeErr := rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read zip entry %q: %w", name, readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close zip entry %q: %w", name, closeErr)
		}
		if int64(len(data)) > limits.MaxEntryBytes {
			return nil, fmt.Errorf("%w: entry %q exceeds single-entry limit %d bytes", ErrZipBomb, name, limits.MaxEntryBytes)
		}
		totalUncompressed += int64(len(data))
		if totalUncompressed > limits.MaxTotalUncompressedBytes {
			return nil, fmt.Errorf("%w: total uncompressed bytes %d exceeds limit %d", ErrZipBomb, totalUncompressed, limits.MaxTotalUncompressedBytes)
		}

		// Enforce compression ratio check on non-trivial entries to stop high-ratio deflate bombs.
		if int64(len(data)) >= limits.MinRatioCheckBytes && f.Method != zip.Store {
			if f.CompressedSize64 == 0 {
				return nil, fmt.Errorf("%w: entry %q has zero compressed size with %d uncompressed bytes", ErrZipBomb, name, len(data))
			}
			ratio := float64(len(data)) / float64(f.CompressedSize64)
			if ratio > limits.MaxCompressionRatio {
				return nil, fmt.Errorf("%w: entry %q compression ratio %.1fx exceeds limit %.1fx", ErrZipBomb, name, ratio, limits.MaxCompressionRatio)
			}
		}

		arch.Order = append(arch.Order, name)
		arch.Files[name] = data
		arch.Methods[name] = f.Method
	}

	return arch, nil
}

// WriteArchive deterministically writes the archive back to a ZIP byte buffer.
func (a *SafeZipArchive) WriteArchive() ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range a.Order {
		data, ok := a.Files[name]
		if !ok {
			continue
		}
		hdr := &zip.FileHeader{
			Name:   name,
			Method: zip.Deflate,
		}
		if m, exists := a.Methods[name]; exists && m == zip.Store {
			hdr.Method = zip.Store
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("create zip entry %q: %w", name, err)
		}
		if _, err := w.Write(data); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("write zip entry %q: %w", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("finalize zip archive: %w", err)
	}
	return buf.Bytes(), nil
}

func validateZipEntryName(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty zip entry name")
	}
	if strings.ContainsRune(raw, 0) || strings.Contains(raw, "\\") {
		return "", fmt.Errorf("unsafe zip entry name %q", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("absolute zip entry path %q", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path traversal in zip entry %q", raw)
		}
	}
	clean := path.Clean(raw)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("invalid cleaned zip entry %q", raw)
	}
	if strings.HasSuffix(raw, "/") {
		return clean + "/", nil
	}
	return clean, nil
}

// EscapeXMLText escapes s for safe inclusion in XML 1.0 text nodes and strips illegal control characters.
func EscapeXMLText(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size == 1 {
			s = s[1:]
			continue
		}
		s = s[size:]
		if !isValidXML10Rune(r) {
			continue
		}
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// EscapeXMLAttr escapes s for safe inclusion inside XML double-quoted attribute values.
func EscapeXMLAttr(s string) string {
	return EscapeXMLText(s)
}

func isValidXML10Rune(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

// ValidateXMLWellFormed strictly parses XML bytes and rejects DTD/ENTITY declarations (XXE defense).
func ValidateXMLWellFormed(data []byte) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("%w: empty xml document", ErrUnsafeXML)
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = map[string]string{}
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrUnsafeXML, err)
		}
		if dir, ok := tok.(xml.Directive); ok {
			upper := strings.ToUpper(string(dir))
			if strings.Contains(upper, "DOCTYPE") || strings.Contains(upper, "ENTITY") {
				return fmt.Errorf("%w: forbidden XML DTD/ENTITY directive", ErrUnsafeXML)
			}
		}
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func newVFSHTTPClient() *http.Client {
	return &http.Client{
		Timeout: defaultVFSHTTPTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("redirects are forbidden for vfs stream requests")
		},
	}
}

// validateVFSStreamURL ensures the URL is http/https and never targets cloud metadata or credentialed URLs.
func validateVFSStreamURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("invalid vfs_stream_url")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported vfs_stream_url scheme %q", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("vfs_stream_url must not contain embedded credentials")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || host == "metadata.google.internal" || host == "metadata.goog" || host == "instance-data" {
		return nil, fmt.Errorf("vfs_stream_url targets forbidden metadata host %q", host)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || ip == awsMetaV6 {
			return nil, fmt.Errorf("vfs_stream_url targets forbidden IP %s", ip.String())
		}
	}
	return u, nil
}

func fetchVFSStream(ctx context.Context, client *http.Client, rawURL, pluginToken string, maxBytes int64) ([]byte, error) {
	u, err := validateVFSStreamURL(rawURL)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = newVFSHTTPClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build vfs stream GET request: %w", err)
	}
	if tok := strings.TrimSpace(pluginToken); tok != "" {
		req.Header.Set("X-FDBase-Plugin-Token", tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), pluginToken))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("vfs stream GET failed with HTTP %d", resp.StatusCode)
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxArchiveBytes
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read vfs stream body: %s", scrubSecrets(err.Error(), pluginToken))
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: vfs stream payload exceeds max %d bytes", ErrZipBomb, maxBytes)
	}
	return data, nil
}

func putVFSStream(ctx context.Context, client *http.Client, rawURL, pluginToken, contentType, expectedSHA256 string, payload []byte) error {
	u, err := validateVFSStreamURL(rawURL)
	if err != nil {
		return err
	}
	if client == nil {
		client = newVFSHTTPClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build vfs stream PUT request: %w", err)
	}
	req.ContentLength = int64(len(payload))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if tok := strings.TrimSpace(pluginToken); tok != "" {
		req.Header.Set("X-FDBase-Plugin-Token", tok)
	}
	if exp := strings.TrimSpace(expectedSHA256); exp != "" {
		req.Header.Set("X-Expected-SHA256", exp)
	}
	req.Header.Set("X-Content-SHA256", sha256Hex(payload))

	resp, err := client.Do(req)
	if err != nil {
		return errors.New(scrubSecrets(err.Error(), pluginToken))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("vfs stream PUT failed with HTTP %d", resp.StatusCode)
	}
	return nil
}

func scrubSecrets(msg string, secrets ...string) string {
	out := strings.TrimSpace(msg)
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	out = reAuthSecret.ReplaceAllString(out, "[REDACTED]")
	out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	out = reURLUserInfo.ReplaceAllString(out, "${1}[REDACTED]@")
	if len(out) > 512 {
		out = out[:512] + "..."
	}
	return out
}
