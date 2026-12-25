package security

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

const (
	// MaxInlineCIDBitmapBytes caps base64 data: URL inlining; larger bitmaps use api_proxy -> blob: URLs.
	MaxInlineCIDBitmapBytes = 64 * 1024

	// DefaultAttachmentMaxBytes is the per-attachment hard size limit (50 MiB).
	DefaultAttachmentMaxBytes = 50 * 1024 * 1024

	// DefaultArchiveMaxUncompressedBytes caps cumulative decompressed bytes (100 MiB).
	DefaultArchiveMaxUncompressedBytes = 100 * 1024 * 1024

	// DefaultArchiveMaxRatio caps decompressed/compressed ratio (20:1) to defeat zip bombs.
	DefaultArchiveMaxRatio = 20

	// DefaultArchiveMaxDepth caps nested archive recursion depth.
	DefaultArchiveMaxDepth = 3

	// InnerBodyIframeCSP is the strict zero-script, zero-network CSP embedded into srcdoc previews.
	InnerBodyIframeCSP = "default-src 'none'; img-src data: blob:; style-src 'unsafe-inline'; font-src 'none'; connect-src 'none'; frame-src 'none'; base-uri 'none'; form-action 'none'"
)

// CIDAsset is returned by a CIDResolver for inline cid: image references.
type CIDAsset struct {
	ContentID    string
	DeclaredMIME string
	Data         []byte
	ProxyID      string // opaque token/ID used by outer api_proxy when len(Data) >= 64 KiB
}

// CIDResolver resolves a cid:<id> reference from CAS storage.
type CIDResolver func(contentID string) (*CIDAsset, bool)

// SanitizeOptions configures strict HTML email sanitization.
type SanitizeOptions struct {
	CIDResolver         CIDResolver
	AllowExternalImages bool // MUST default to false (zero tracking pixels by default)
}

// SanitizeResult returns the clean HTML plus telemetry for UI privacy banners.
type SanitizeResult struct {
	HTML                  string   `json:"html"`
	BlockedExternalImages int      `json:"blocked_external_images"`
	BlockedTrackingPixels int      `json:"blocked_tracking_pixels"`
	InlinedCIDBitmaps     int      `json:"inlined_cid_bitmaps"`
	ProxiedCIDBitmaps     []string `json:"proxied_cid_bitmaps,omitempty"`
	ProxiedExternalImages []string `json:"proxied_external_images,omitempty"`
	BlockedSVGInline      int      `json:"blocked_svg_inline"`
}

// AttachmentSafetyStatus classifies attachment safety at ingest and preview.
type AttachmentSafetyStatus string

const (
	AttachmentSafe               AttachmentSafetyStatus = "safe"
	AttachmentBlockedExecutable  AttachmentSafetyStatus = "blocked_executable"
	AttachmentMacroWarning       AttachmentSafetyStatus = "macro_warning"
	AttachmentArchiveBombSuspect AttachmentSafetyStatus = "archive_bomb_suspected"
	AttachmentTooLarge           AttachmentSafetyStatus = "too_large"
)

// AttachmentLimits controls attachment inspection thresholds.
type AttachmentLimits struct {
	MaxFileBytes         int64
	MaxUncompressedBytes int64
	MaxCompressionRatio  int
	MaxNestingDepth      int
}

// AttachmentSafetyReport summarizes attachment inspection outcomes.
type AttachmentSafetyReport struct {
	Status          AttachmentSafetyStatus `json:"status"`
	DetectedMIME    string                 `json:"detected_mime"`
	HasMacro        bool                   `json:"has_macro"`
	BlockDownloadUI bool                   `json:"block_download_ui"`
	PreviewViaL2    bool                   `json:"preview_via_l2"`
	Reason          string                 `json:"reason,omitempty"`
}

var allowedHTMLTags = map[string]bool{
	"p": true, "br": true, "div": true, "span": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"strong": true, "b": true, "em": true, "i": true, "u": true, "s": true, "del": true,
	"blockquote": true, "pre": true, "code": true, "hr": true,
	"ul": true, "ol": true, "li": true,
	"table": true, "thead": true, "tbody": true, "tfoot": true, "tr": true, "td": true, "th": true,
	"a": true, "img": true,
}

var droppedSubtreeTags = map[string]bool{
	"script": true, "style": true, "iframe": true, "frame": true, "frameset": true,
	"object": true, "embed": true, "applet": true, "form": true, "input": true,
	"button": true, "select": true, "textarea": true, "svg": true, "math": true,
	"link": true, "meta": true, "base": true, "head": true, "title": true,
	"noscript": true, "template": true, "audio": true, "video": true, "source": true,
}

var allowedInlineCSSProps = map[string]bool{
	"color":            true,
	"background-color": true,
	"font-weight":      true,
	"font-style":       true,
	"text-align":       true,
	"text-decoration":  true,
	"border-collapse":  true,
	"padding":          true,
	"margin":           true,
	"vertical-align":   true,
}

var knownTrackerDomainFragments = []string{
	"open.mail", "track.", "pixel.", "beacon.", "mailtrack.", "sendgrid.net/wf/open",
	"list-manage.com/track", "hubspotlinks", "yesware.com", "mixmax.com", "doubleclick.net",
}

// SanitizeEmailHTML performs strict W3C HTML5 AST sanitization:
//   - Strips scripts, iframes, forms, objects, SVGs, event handlers, and unsafe CSS.
//   - Blocks external images and 1x1/0x0 tracking pixels by default (rewriting src -> data-blocked-src).
//   - Maps safe inline cid: bitmaps (png/jpeg/gif/webp only; STRICTLY forbids image/svg+xml).
func SanitizeEmailHTML(rawHTML string, opts SanitizeOptions) (SanitizeResult, error) {
	var res SanitizeResult
	if strings.TrimSpace(rawHTML) == "" {
		return res, nil
	}

	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return res, fmt.Errorf("security: parse html: %w", err)
	}

	var out bytes.Buffer
	var render func(n *html.Node)
	render = func(n *html.Node) {
		switch n.Type {
		case html.DocumentNode:
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				render(c)
			}
		case html.TextNode:
			out.WriteString(stdhtml.EscapeString(n.Data))
		case html.ElementNode:
			tag := strings.ToLower(n.Data)
			if droppedSubtreeTags[tag] {
				return
			}
			// Unwrap structural wrappers like <html> / <body> / <font> while keeping safe children.
			if !allowedHTMLTags[tag] {
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					render(c)
				}
				return
			}
			// Drop concealed elements outright to eliminate visual-vs-DOM mismatch.
			if isConcealedElement(n) {
				return
			}

			if tag == "img" {
				renderSanitizedImage(n, opts, &res, &out)
				return
			}

			out.WriteByte('<')
			out.WriteString(tag)
			attrs := sanitizeElementAttrs(tag, n.Attr)
			for _, a := range attrs {
				out.WriteByte(' ')
				out.WriteString(a.Key)
				out.WriteString(`="`)
				out.WriteString(stdhtml.EscapeString(a.Val))
				out.WriteByte('"')
			}
			out.WriteByte('>')

			if tag == "br" || tag == "hr" {
				return
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				render(c)
			}
			out.WriteString("</")
			out.WriteString(tag)
			out.WriteByte('>')
		}
	}

	render(doc)
	res.HTML = out.String()
	return res, nil
}

func renderSanitizedImage(n *html.Node, opts SanitizeOptions, res *SanitizeResult, out *bytes.Buffer) {
	var src, alt, width, height, style string
	for _, a := range n.Attr {
		switch strings.ToLower(strings.TrimSpace(a.Key)) {
		case "src":
			src = strings.TrimSpace(a.Val)
		case "alt":
			alt = strings.TrimSpace(a.Val)
		case "width":
			width = strings.TrimSpace(a.Val)
		case "height":
			height = strings.TrimSpace(a.Val)
		case "style":
			style = strings.TrimSpace(a.Val)
		}
	}
	if style != "" {
		decls := parseStyleDeclarations(style)
		if width == "" {
			width = decls["width"]
		}
		if height == "" {
			height = decls["height"]
		}
	}
	if src == "" {
		return
	}

	lowerSrc := strings.ToLower(src)
	// 1. Handle inline cid: references via safe bitmap verification.
	if strings.HasPrefix(lowerSrc, "cid:") {
		cid := strings.Trim(src[4:], "<> \t\r\n")
		if opts.CIDResolver == nil {
			return
		}
		asset, ok := opts.CIDResolver(cid)
		if !ok || asset == nil || len(asset.Data) == 0 {
			return
		}
		safeMIME, allowed := SniffSafeBitmapMIME(asset.Data, asset.DeclaredMIME)
		if !allowed {
			if strings.Contains(strings.ToLower(asset.DeclaredMIME), "svg") || looksLikeSVG(asset.Data) {
				res.BlockedSVGInline++
			}
			return
		}
		out.WriteString(`<img alt="`)
		out.WriteString(stdhtml.EscapeString(alt))
		out.WriteByte('"')
		if len(asset.Data) < MaxInlineCIDBitmapBytes {
			res.InlinedCIDBitmaps++
			out.WriteString(` src="data:`)
			out.WriteString(safeMIME)
			out.WriteString(`;base64,`)
			out.WriteString(base64.StdEncoding.EncodeToString(asset.Data))
			out.WriteByte('"')
		} else {
			proxyID := asset.ProxyID
			if proxyID == "" {
				proxyID = cid
			}
			res.ProxiedCIDBitmaps = append(res.ProxiedCIDBitmaps, proxyID)
			out.WriteString(` data-cid-proxy-id="`)
			out.WriteString(stdhtml.EscapeString(proxyID))
			out.WriteString(`" data-cid-mime="`)
			out.WriteString(safeMIME)
			out.WriteByte('"')
		}
		out.WriteByte('>')
		return
	}

	// 2. Reject javascript:, vbscript:, and SVG/forged data: URIs by decoding & magic-bytes sniffing.
	if strings.HasPrefix(lowerSrc, "data:") {
		if strings.HasPrefix(lowerSrc, "data:image/svg") {
			res.BlockedSVGInline++
			return
		}
		commaIdx := strings.IndexByte(src, ',')
		if commaIdx <= 5 || len(src) > MaxInlineCIDBitmapBytes*2 {
			return
		}
		meta := strings.ToLower(src[5:commaIdx])
		if !strings.HasSuffix(meta, ";base64") {
			return
		}
		declaredMIME := strings.TrimSuffix(meta, ";base64")
		decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(src[commaIdx+1:]))
		if decErr != nil || len(decoded) == 0 || len(decoded) >= MaxInlineCIDBitmapBytes {
			return
		}
		safeMIME, allowed := SniffSafeBitmapMIME(decoded, declaredMIME)
		if !allowed {
			if looksLikeSVG(decoded) || strings.Contains(declaredMIME, "svg") {
				res.BlockedSVGInline++
			}
			return
		}
		out.WriteString(`<img alt="`)
		out.WriteString(stdhtml.EscapeString(alt))
		out.WriteString(`" src="data:`)
		out.WriteString(safeMIME)
		out.WriteString(`;base64,`)
		out.WriteString(base64.StdEncoding.EncodeToString(decoded))
		out.WriteString(`">`)
		return
	}

	// 3. External http(s) images: detect tracking pixels and block by default.
	if !isSafeHTTPURL(src) {
		return
	}
	if isTrackingPixel(src, width, height) {
		res.BlockedTrackingPixels++
		res.BlockedExternalImages++
		return
	}

	if !opts.AllowExternalImages {
		res.BlockedExternalImages++
		out.WriteString(`<img alt="`)
		out.WriteString(stdhtml.EscapeString(alt))
		out.WriteString(`" data-blocked-src="`)
		out.WriteString(stdhtml.EscapeString(src))
		out.WriteString(`">`)
		return
	}

	// Even when the user opts in to display external images, NEVER emit direct src="https://..."
	// (which would conflict with inner CSP img-src data: blob: and leak client IP/Referer).
	// Route through cookie-free server image proxy hydrated by the outer workbench into safe raster data: URIs.
	res.ProxiedExternalImages = append(res.ProxiedExternalImages, src)
	out.WriteString(`<img alt="`)
	out.WriteString(stdhtml.EscapeString(alt))
	out.WriteString(`" data-proxy-external-src="`)
	out.WriteString(stdhtml.EscapeString(src))
	out.WriteString(`">`)
}

// SniffSafeBitmapMIME validates magic bytes and permits ONLY png/jpeg/gif/webp.
// Strictly blocks image/svg+xml even if declared as another MIME type.
func SniffSafeBitmapMIME(data []byte, declaredMIME string) (string, bool) {
	if len(data) < 4 {
		return "", false
	}
	if strings.Contains(strings.ToLower(declaredMIME), "svg") || looksLikeSVG(data) {
		return "", false
	}
	detected := http.DetectContentType(data)
	switch detected {
	case "image/png":
		if bytes.HasPrefix(data, []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}) {
			return "image/png", true
		}
	case "image/jpeg":
		if bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}) {
			return "image/jpeg", true
		}
	case "image/gif":
		if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
			return "image/gif", true
		}
	case "image/webp":
		if len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
			return "image/webp", true
		}
	}
	return "", false
}

func looksLikeSVG(data []byte) bool {
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	s := strings.ToLower(strings.TrimSpace(string(head)))
	return strings.Contains(s, "<svg") || strings.Contains(s, "<!doctype svg") ||
		(strings.HasPrefix(s, "<?xml") && strings.Contains(s, "svg"))
}

func isTrackingPixel(rawURL, width, height string) bool {
	w := parseDimensionPx(width)
	h := parseDimensionPx(height)
	if (w >= 0 && w <= 1) && (h >= 0 && h <= 1) {
		return true
	}
	lower := strings.ToLower(rawURL)
	for _, frag := range knownTrackerDomainFragments {
		if strings.Contains(lower, frag) {
			return true
		}
	}
	return false
}

func parseDimensionPx(v string) int {
	v = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "px")))
	if v == "" {
		return -1
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return -1
	}
	return n
}

func sanitizeElementAttrs(tag string, attrs []html.Attribute) []html.Attribute {
	out := make([]html.Attribute, 0, len(attrs)+2)
	hasHref := false
	for _, a := range attrs {
		key := strings.ToLower(strings.TrimSpace(a.Key))
		val := strings.TrimSpace(a.Val)
		// Drop all event handlers (on*) and non-standard protocols.
		if strings.HasPrefix(key, "on") || key == "srcdoc" || key == "formaction" || key == "xlink:href" {
			continue
		}
		switch key {
		case "href":
			if tag == "a" && isSafeLinkURL(val) {
				out = append(out, html.Attribute{Key: "href", Val: val})
				hasHref = true
			}
		case "style":
			if safeCSS := sanitizeInlineCSS(val); safeCSS != "" {
				out = append(out, html.Attribute{Key: "style", Val: safeCSS})
			}
		case "colspan", "rowspan":
			if tag == "td" || tag == "th" {
				if n, err := strconv.Atoi(val); err == nil && n > 0 && n <= 100 {
					out = append(out, html.Attribute{Key: key, Val: strconv.Itoa(n)})
				}
			}
		case "title":
			if len(val) <= 200 {
				out = append(out, html.Attribute{Key: "title", Val: val})
			}
		}
	}
	if tag == "a" && hasHref {
		out = append(out,
			html.Attribute{Key: "target", Val: "_blank"},
			html.Attribute{Key: "rel", Val: "noopener noreferrer nofollow"},
		)
	}
	return out
}

func sanitizeInlineCSS(raw string) string {
	lower := strings.ToLower(raw)
	// Hard-block CSS exfiltration, expression injection, and UI redressing overlays.
	if strings.Contains(lower, "url(") ||
		strings.Contains(lower, "expression(") ||
		strings.Contains(lower, "javascript:") ||
		strings.Contains(lower, "@import") ||
		strings.Contains(lower, "-moz-binding") ||
		strings.Contains(lower, "behavior:") {
		return ""
	}
	decls := parseStyleDeclarations(raw)
	if len(decls) == 0 {
		return ""
	}
	var kept []string
	for k, v := range decls {
		if !allowedInlineCSSProps[k] {
			continue
		}
		if strings.ContainsAny(v, "<>\"'()\\") {
			continue
		}
		kept = append(kept, k+":"+v)
	}
	return strings.Join(kept, ";")
}

func isSafeHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	s := strings.ToLower(u.Scheme)
	return (s == "https" || s == "http") && u.Host != ""
}

func isSafeLinkURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "http":
		return u.Host != ""
	case "mailto":
		return u.Opaque != ""
	default:
		return false
	}
}

// BuildInnerIframeSrcdoc wraps sanitized HTML in a self-contained zero-script CSP document
// designed to run inside an inner <iframe sandbox="allow-popups allow-popups-to-escape-sandbox">.
func BuildInnerIframeSrcdoc(sanitizedHTML string) string {
	return `<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="` +
		InnerBodyIframeCSP +
		`"><style>body{margin:0;padding:12px;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;font-size:14px;line-height:1.6;word-break:break-word}img{max-width:100%;height:auto}table{border-collapse:collapse;max-width:100%}</style></head><body>` +
		sanitizedHTML +
		`</body></html>`
}

var dangerousExtensions = map[string]bool{
	".exe": true, ".scr": true, ".bat": true, ".cmd": true, ".com": true,
	".msi": true, ".ps1": true, ".vbs": true, ".vbe": true, ".js": true,
	".jse": true, ".hta": true, ".lnk": true, ".iso": true, ".img": true,
	".dmg": true, ".pkg": true, ".sh": true, ".jar": true, ".dll": true,
	".pif": true, ".cpl": true, ".wsf": true, ".reg": true,
}

var officeMacroExtensions = map[string]bool{
	".docm": true, ".xlsm": true, ".pptm": true, ".dotm": true, ".xltm": true, ".potm": true,
}

var l2PreviewableExtensions = map[string]bool{
	".pdf": true, ".docx": true, ".xlsx": true, ".pptx": true, ".doc": true, ".xls": true, ".ppt": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".txt": true, ".csv": true,
}

// InspectAttachment performs dual extension + Magic Bytes executable blocking, Office macro detection,
// and zip/gzip compression-bomb circuit breaking.
func InspectAttachment(filename string, data []byte, limits AttachmentLimits) AttachmentSafetyReport {
	if limits.MaxFileBytes <= 0 {
		limits.MaxFileBytes = DefaultAttachmentMaxBytes
	}
	if limits.MaxUncompressedBytes <= 0 {
		limits.MaxUncompressedBytes = DefaultArchiveMaxUncompressedBytes
	}
	if limits.MaxCompressionRatio <= 0 {
		limits.MaxCompressionRatio = DefaultArchiveMaxRatio
	}
	if limits.MaxNestingDepth <= 0 {
		limits.MaxNestingDepth = DefaultArchiveMaxDepth
	}

	report := AttachmentSafetyReport{
		Status:       AttachmentSafe,
		DetectedMIME: http.DetectContentType(data),
	}

	if int64(len(data)) > limits.MaxFileBytes {
		report.Status = AttachmentTooLarge
		report.BlockDownloadUI = true
		report.Reason = fmt.Sprintf("attachment size %d exceeds max %d bytes", len(data), limits.MaxFileBytes)
		return report
	}

	ext := strings.ToLower(path.Ext(strings.TrimSpace(filename)))
	// 1. Extension + Magic Bytes executable check (blocks renamed binaries like malware.exe -> invoice.pdf).
	if dangerousExtensions[ext] || hasExecutableMagic(data) {
		report.Status = AttachmentBlockedExecutable
		report.BlockDownloadUI = true
		report.Reason = "blocked executable or active script attachment"
		return report
	}

	// 2. Archive bomb & OOXML macro inspection for ZIP-based formats (.zip, .docx, .xlsx, .pptx, .docm, .xlsm).
	if bytes.HasPrefix(data, []byte{'P', 'K', 0x03, 0x04}) || ext == ".zip" {
		hasMacro, err := inspectZipRecursive(data, 1, limits)
		if err != nil {
			report.Status = AttachmentArchiveBombSuspect
			report.BlockDownloadUI = true
			report.Reason = err.Error()
			return report
		}
		if hasMacro || officeMacroExtensions[ext] {
			report.Status = AttachmentMacroWarning
			report.HasMacro = true
			report.PreviewViaL2 = true // Route through macro-disabled ext-office-preview
			report.Reason = "office macro project detected (vbaProject.bin)"
			return report
		}
	}

	// 3. Gzip bomb check.
	if bytes.HasPrefix(data, []byte{0x1F, 0x8B}) || ext == ".gz" {
		if err := inspectGzipBomb(data, limits); err != nil {
			report.Status = AttachmentArchiveBombSuspect
			report.BlockDownloadUI = true
			report.Reason = err.Error()
			return report
		}
	}

	// 4. Legacy OLE2 Office macro check (.doc/.xls/.ppt).
	if bytes.HasPrefix(data, []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}) {
		if bytes.Contains(data, []byte("_VBA_PROJECT")) || bytes.Contains(data, []byte("VBA_PROJECT")) || officeMacroExtensions[ext] {
			report.Status = AttachmentMacroWarning
			report.HasMacro = true
			report.PreviewViaL2 = true
			report.Reason = "legacy OLE2 Office macro stream detected"
			return report
		}
	}

	if l2PreviewableExtensions[ext] && !looksLikeSVG(data) {
		report.PreviewViaL2 = true
	}
	return report
}

func hasExecutableMagic(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	// Windows PE (MZ), Linux ELF, macOS Mach-O / Universal binary, Windows .lnk, Shell script shebang.
	if bytes.HasPrefix(data, []byte{'M', 'Z'}) ||
		bytes.HasPrefix(data, []byte{0x7F, 'E', 'L', 'F'}) ||
		bytes.HasPrefix(data, []byte{0xFE, 0xED, 0xFA, 0xCE}) ||
		bytes.HasPrefix(data, []byte{0xFE, 0xED, 0xFA, 0xCF}) ||
		bytes.HasPrefix(data, []byte{0xCE, 0xFA, 0xED, 0xFE}) ||
		bytes.HasPrefix(data, []byte{0xCF, 0xFA, 0xED, 0xFE}) ||
		bytes.HasPrefix(data, []byte{0xCA, 0xFE, 0xBA, 0xBE}) ||
		bytes.HasPrefix(data, []byte{0x4C, 0x00, 0x00, 0x00, 0x01, 0x14, 0x02, 0x00}) ||
		bytes.HasPrefix(data, []byte("#!")) {
		return true
	}
	return false
}

func inspectZipRecursive(data []byte, depth int, limits AttachmentLimits) (bool, error) {
	if depth > limits.MaxNestingDepth {
		return false, fmt.Errorf("archive nesting depth %d exceeds max %d", depth, limits.MaxNestingDepth)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return false, fmt.Errorf("malformed zip archive: %w", err)
	}

	var totalUncompressed int64
	hasMacro := false
	compressedTotal := int64(len(data))
	if compressedTotal <= 0 {
		compressedTotal = 1
	}

	for _, f := range zr.File {
		lowerName := strings.ToLower(f.Name)
		if strings.HasSuffix(lowerName, "vbaproject.bin") || strings.Contains(lowerName, "/vba/") {
			hasMacro = true
		}

		// Check declared size first, then verify actual streamed bytes (defeats forged zip headers).
		if int64(f.UncompressedSize64) > limits.MaxUncompressedBytes {
			return hasMacro, errors.New("zip entry declared uncompressed size exceeds limit")
		}

		rc, err := f.Open()
		if err != nil {
			return hasMacro, fmt.Errorf("open zip entry: %w", err)
		}
		remaining := limits.MaxUncompressedBytes - totalUncompressed + 1
		limited := io.LimitReader(rc, remaining)
		entryBytes, readErr := io.ReadAll(limited)
		_ = rc.Close()
		if readErr != nil {
			return hasMacro, fmt.Errorf("read zip entry: %w", readErr)
		}

		totalUncompressed += int64(len(entryBytes))
		if totalUncompressed > limits.MaxUncompressedBytes {
			return hasMacro, fmt.Errorf("total uncompressed archive bytes exceed %d", limits.MaxUncompressedBytes)
		}
		if totalUncompressed/compressedTotal > int64(limits.MaxCompressionRatio) {
			return hasMacro, fmt.Errorf("archive compression ratio exceeds %d:1 limit", limits.MaxCompressionRatio)
		}

		// Recurse into nested ZIPs.
		if bytes.HasPrefix(entryBytes, []byte{'P', 'K', 0x03, 0x04}) {
			nestedMacro, nerr := inspectZipRecursive(entryBytes, depth+1, limits)
			if nerr != nil {
				return hasMacro || nestedMacro, nerr
			}
			hasMacro = hasMacro || nestedMacro
		}
	}
	return hasMacro, nil
}

func inspectGzipBomb(data []byte, limits AttachmentLimits) error {
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("malformed gzip archive: %w", err)
	}
	defer gr.Close()

	compressedTotal := int64(len(data))
	if compressedTotal <= 0 {
		compressedTotal = 1
	}
	n, err := io.Copy(io.Discard, io.LimitReader(gr, limits.MaxUncompressedBytes+1))
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if n > limits.MaxUncompressedBytes {
		return fmt.Errorf("gzip uncompressed size exceeds %d bytes", limits.MaxUncompressedBytes)
	}
	if n/compressedTotal > int64(limits.MaxCompressionRatio) {
		return fmt.Errorf("gzip compression ratio exceeds %d:1 limit", limits.MaxCompressionRatio)
	}
	return nil
}
