package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	defaultTypstTimeout     = 15 * time.Second
	maxTypstTimeout         = 120 * time.Second
	defaultTypstMaxPDFBytes = 50 << 20 // 50 MiB
	maxTypstSourceBytes     = 4 << 20  // 4 MiB
	typstInstallHint        = "Typst CLI (Apache-2.0) is not available in this environment. Install via 'brew install typst', 'cargo install typst-cli', or download a static binary from https://github.com/typst/typst/releases, then configure --typst-bin or FDBASE_TYPST_BIN."
)

var (
	// ErrUnsafeTypstSource signals a generated .typ source failed static security verification.
	ErrUnsafeTypstSource = errors.New("typst source failed safety validation")

	reTypstLangSanitize  = regexp.MustCompile(`[^A-Za-z0-9_+#.-]`)
	reTypstFontSanitize  = regexp.MustCompile(`[^A-Za-z0-9 _.-]`)
	reMarkdownOrdered    = regexp.MustCompile(`^\s*(\d+)\.\s+(.*)$`)
	reMarkdownUnordered  = regexp.MustCompile(`^\s*[-*+]\s+(.*)$`)
	reMarkdownCallout    = regexp.MustCompile(`^>\s*\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]\s*(.*)$`)
	reMarkdownDirective  = regexp.MustCompile(`^:::callout(?:\s+([A-Za-z]+))?(?:\s+(.*))?$`)
	reMarkdownLink       = regexp.MustCompile(`\[([^\]\n]+)\]\(([^)\s]+)\)`)
	reMarkdownInlineCode = regexp.MustCompile("`([^`\n]+)`")
	reMarkdownBold       = regexp.MustCompile(`\*\*([^\*\n]+)\*\*`)
	reMarkdownItalic     = regexp.MustCompile(`\*([^\*\n]+)\*`)
	reTypstForbiddenCall = regexp.MustCompile(`(?i)#\s*(read|image|include|import|csv|json|yaml|xml|toml|cbor|bytes|plugin|eval|sys)\b|#\s*[\(\{]`)
)

// TypstDocumentIR is the subset of fdb.docir/v2 Document modality consumed by office.render_pdf_typst.
type TypstDocumentIR struct {
	Schema    string             `json:"schema,omitempty"`
	Modality  string             `json:"modality,omitempty"`
	DocMeta   *TypstDocMetaIR    `json:"doc_meta,omitempty"`
	Furniture *TypstFurnitureIR  `json:"furniture,omitempty"`
	Body      *TypstDocBodyIR    `json:"body,omitempty"`
	Blocks    []TypstDocBlockIR  `json:"blocks,omitempty"` // Convenience top-level fallback
}

// TypstDocMetaIR carries document title/author metadata.
type TypstDocMetaIR struct {
	Title    string `json:"title,omitempty"`
	Subtitle string `json:"subtitle,omitempty"`
	Author   string `json:"author,omitempty"`
	Language string `json:"language,omitempty"`
}

// TypstFurnitureIR carries header/footer text runs.
type TypstFurnitureIR struct {
	Headers []TypstFurnitureItem `json:"headers,omitempty"`
	Footers []TypstFurnitureItem `json:"footers,omitempty"`
}

// TypstFurnitureItem represents a single header or footer entry.
type TypstFurnitureItem struct {
	Scope string             `json:"scope,omitempty"`
	Text  string             `json:"text,omitempty"`
	Runs  []TypstInlineRunIR `json:"runs,omitempty"`
}

// TypstDocBodyIR holds the top-level document block tree.
type TypstDocBodyIR struct {
	Blocks []TypstDocBlockIR `json:"blocks"`
}

// TypstInlineMarkIR represents an inline text mark (bold, italic, code, link, etc.).
type TypstInlineMarkIR struct {
	Type string `json:"type"`
	Href string `json:"href,omitempty"`
}

// TypstInlineRunIR represents an inline run in fdb.docir/v2.
type TypstInlineRunIR struct {
	Kind  string              `json:"kind,omitempty"`
	Text  string              `json:"text"`
	Marks []TypstInlineMarkIR `json:"marks,omitempty"`
}

// TypstTableCellIR represents a single cell in a Document IR table.
type TypstTableCellIR struct {
	Text     string            `json:"text,omitempty"`
	Inlines  []TypstInlineRunIR `json:"inlines,omitempty"`
	Children []TypstDocBlockIR `json:"children,omitempty"`
}

// TypstTableRowIR represents a row in a Document IR table.
type TypstTableRowIR struct {
	Cells []TypstTableCellIR `json:"cells"`
}

// TypstDocBlockIR represents a single block node in fdb.docir/v2 Document modality.
type TypstDocBlockIR struct {
	ID       string             `json:"id,omitempty"`
	Type     string             `json:"type"` // heading | paragraph | list | code | table | callout | blockquote | divider | toggle
	Props    map[string]any     `json:"props,omitempty"`
	Text     string             `json:"text,omitempty"`
	Inlines  []TypstInlineRunIR `json:"inlines,omitempty"`
	Items    []string           `json:"items,omitempty"`
	Children []TypstDocBlockIR  `json:"children,omitempty"`
	Rows     []TypstTableRowIR  `json:"rows,omitempty"`
}

// RenderPDFTypstRequest defines inputs for office.render_pdf_typst.
type RenderPDFTypstRequest struct {
	Title             string           `json:"title,omitempty"`
	Subtitle          string           `json:"subtitle,omitempty"`
	Author            string           `json:"author,omitempty"`
	HeaderText        string           `json:"header_text,omitempty"`
	FooterText        string           `json:"footer_text,omitempty"`
	PageSize          string           `json:"page_size,omitempty"` // "a4" | "us-letter" | "a5"
	AccentColor       string           `json:"accent_color,omitempty"`
	FontFamily        string           `json:"font_family,omitempty"`
	Markdown          string           `json:"markdown,omitempty"`
	DocumentIR        *TypstDocumentIR `json:"document_ir,omitempty"`
	CompileOnlySource bool             `json:"compile_only_source,omitempty"`
}

// TypstExecOptions configures the optional Typst CLI execution sandbox.
type TypstExecOptions struct {
	TypstBin    string
	FontDir     string
	Timeout     time.Duration
	MaxPDFBytes int64
}

// TypstRenderResult holds the transpiled .typ source and optional compiled PDF bytes.
type TypstRenderResult struct {
	TypstAvailable    bool   `json:"typst_available"`
	Compiled          bool   `json:"compiled"`
	TypstSource       string `json:"typst_source"`
	TypstSourceSHA256 string `json:"typst_source_sha256"`
	InstallHint       string `json:"install_hint,omitempty"`
	PDFBytes          []byte `json:"-"`
}

// RenderPDFWithTypst deterministically transpiles Markdown or Document IR into hardened Typst
// source code (defending against #read/#image/#import/path-traversal injection) and, when a
// Typst CLI binary is available, compiles it to PDF inside an isolated temporary --root directory
// without a shell. When Typst is unavailable, it gracefully returns typst_available=false along
// with the safe .typ source and installation instructions.
func RenderPDFWithTypst(ctx context.Context, req RenderPDFTypstRequest, opts TypstExecOptions) (*TypstRenderResult, error) {
	typSource, err := TranspileToTypst(req)
	if err != nil {
		return nil, err
	}
	if err := ValidateSafeTypstSource(typSource); err != nil {
		return nil, err
	}

	res := &TypstRenderResult{
		TypstSource:       typSource,
		TypstSourceSHA256: sha256Hex([]byte(typSource)),
	}

	if req.CompileOnlySource {
		res.TypstAvailable = false
		res.Compiled = false
		res.InstallHint = typstInstallHint
		return res, nil
	}

	binPath, available, err := resolveTypstBinary(opts.TypstBin)
	if err != nil {
		return nil, err
	}
	if !available {
		res.TypstAvailable = false
		res.Compiled = false
		res.InstallHint = typstInstallHint
		return res, nil
	}

	res.TypstAvailable = true
	pdfBytes, err := compileTypstInSandbox(ctx, binPath, typSource, opts)
	if err != nil {
		return nil, err
	}
	res.Compiled = true
	res.PDFBytes = pdfBytes
	return res, nil
}

// TranspileToTypst deterministically converts Markdown or fdb.docir/v2 Document IR into safe Typst source.
func TranspileToTypst(req RenderPDFTypstRequest) (string, error) {
	if strings.TrimSpace(req.Markdown) == "" && req.DocumentIR == nil {
		return "", errors.New("either markdown or document_ir is required")
	}
	if len(req.Markdown) > maxTypstSourceBytes {
		return "", fmt.Errorf("markdown input exceeds max %d bytes", maxTypstSourceBytes)
	}

	title := strings.TrimSpace(req.Title)
	subtitle := strings.TrimSpace(req.Subtitle)
	author := strings.TrimSpace(req.Author)
	headerText := strings.TrimSpace(req.HeaderText)
	footerText := strings.TrimSpace(req.FooterText)

	if req.DocumentIR != nil {
		if req.DocumentIR.DocMeta != nil {
			if title == "" {
				title = strings.TrimSpace(req.DocumentIR.DocMeta.Title)
			}
			if subtitle == "" {
				subtitle = strings.TrimSpace(req.DocumentIR.DocMeta.Subtitle)
			}
			if author == "" {
				author = strings.TrimSpace(req.DocumentIR.DocMeta.Author)
			}
		}
		if req.DocumentIR.Furniture != nil {
			if headerText == "" && len(req.DocumentIR.Furniture.Headers) > 0 {
				headerText = extractFurnitureText(req.DocumentIR.Furniture.Headers[0])
			}
			if footerText == "" && len(req.DocumentIR.Furniture.Footers) > 0 {
				footerText = extractFurnitureText(req.DocumentIR.Furniture.Footers[0])
			}
		}
	}

	paper := normalizeTypstPaper(req.PageSize)
	accentHex := sanitizeHexColor(req.AccentColor, "1D4ED8")
	fontFamily := sanitizeTypstFont(req.FontFamily)

	var b strings.Builder
	b.Grow(4096)
	b.WriteString("// Generated deterministically by FDBase ext-office-tools (safe Typst bridge)\n")
	b.WriteString("#set document(")
	if title != "" {
		fmt.Fprintf(&b, "title: %s", quoteTypstString(title))
		if author != "" {
			fmt.Fprintf(&b, ", author: %s", quoteTypstString(author))
		}
	} else if author != "" {
		fmt.Fprintf(&b, "author: %s", quoteTypstString(author))
	}
	b.WriteString(")\n")

	// Page setup with corporate header & footer.
	b.WriteString("#set page(\n")
	fmt.Fprintf(&b, "  paper: %s,\n", quoteTypstString(paper))
	b.WriteString("  margin: (top: 2.2cm, bottom: 2.2cm, left: 2.0cm, right: 2.0cm),\n")
	if headerText != "" {
		fmt.Fprintf(&b, "  header: align(right, text(size: 8.5pt, fill: rgb(\"#64748B\"), %s)),\n", quoteTypstString(headerText))
	}
	if footerText != "" {
		fmt.Fprintf(&b, "  footer: grid(columns: (1fr, auto), align(left, text(size: 8.5pt, fill: rgb(\"#64748B\"), %s)), align(right, context text(size: 8.5pt, fill: rgb(\"#64748B\"), counter(page).display(\"1 / 1\", both: true)))),\n", quoteTypstString(footerText))
	} else {
		b.WriteString("  footer: align(right, context text(size: 8.5pt, fill: rgb(\"#64748B\"), counter(page).display(\"1 / 1\", both: true))),\n")
	}
	b.WriteString(")\n")

	// Typography & heading styles.
	if fontFamily != "" {
		fmt.Fprintf(&b, "#set text(font: (%s, \"Noto Sans CJK SC\", \"PingFang SC\", \"Liberation Sans\"), size: 10.5pt, fill: rgb(\"#111827\"))\n", quoteTypstString(fontFamily))
	} else {
		b.WriteString("#set text(font: (\"Noto Sans CJK SC\", \"PingFang SC\", \"Microsoft YaHei\", \"Liberation Sans\"), size: 10.5pt, fill: rgb(\"#111827\"))\n")
	}
	b.WriteString("#set par(leading: 0.72em, justify: false)\n")
	fmt.Fprintf(&b, "#show heading.where(level: 1): it => block(above: 1.4em, below: 0.6em, text(size: 16pt, weight: \"bold\", fill: rgb(\"#%s\"), it.body))\n", accentHex)
	b.WriteString("#show heading.where(level: 2): it => block(above: 1.2em, below: 0.5em, text(size: 13pt, weight: \"bold\", fill: rgb(\"#1F2937\"), it.body))\n")
	b.WriteString("#show heading.where(level: 3): it => block(above: 1.0em, below: 0.4em, text(size: 11.5pt, weight: \"semibold\", fill: rgb(\"#374151\"), it.body))\n\n")

	// Cover / Title banner when title metadata is present.
	if title != "" {
		fmt.Fprintf(&b, "#block(below: 1.2em, width: 100%%, stroke: (bottom: 1.5pt + rgb(\"#%s\")), inset: (bottom: 8pt))[\n", accentHex)
		fmt.Fprintf(&b, "  #text(size: 20pt, weight: \"bold\", fill: rgb(\"#0F172A\"), %s)\n", quoteTypstString(title))
		if subtitle != "" {
			fmt.Fprintf(&b, "  #v(4pt)\n  #text(size: 11pt, fill: rgb(\"#475569\"), %s)\n", quoteTypstString(subtitle))
		}
		if author != "" {
			fmt.Fprintf(&b, "  #v(2pt)\n  #text(size: 9pt, fill: rgb(\"#64748B\"), %s)\n", quoteTypstString(author))
		}
		b.WriteString("]\n\n")
	}

	if req.DocumentIR != nil {
		blocks := req.DocumentIR.Blocks
		if req.DocumentIR.Body != nil && len(req.DocumentIR.Body.Blocks) > 0 {
			blocks = req.DocumentIR.Body.Blocks
		}
		writeTypstIRBlocks(&b, blocks, accentHex)
	} else {
		writeTypstMarkdown(&b, req.Markdown, accentHex)
	}

	out := b.String()
	if len(out) > maxTypstSourceBytes*2 {
		return "", errors.New("transpiled typst source exceeds safety size limit")
	}
	return out, nil
}

// ValidateSafeTypstSource performs a defense-in-depth static audit over generated .typ source to
// ensure no unescaped file-reading, network/package import, or code-evaluation directives appear
// outside quoted Typst string literals.
func ValidateSafeTypstSource(src string) error {
	if strings.ContainsRune(src, 0) {
		return fmt.Errorf("%w: NUL byte in typst source", ErrUnsafeTypstSource)
	}
	stripped := stripTypstQuotedStringsAndEscapes(src)
	if match := reTypstForbiddenCall.FindString(stripped); match != "" {
		return fmt.Errorf("%w: forbidden typst directive %q detected", ErrUnsafeTypstSource, strings.TrimSpace(match))
	}
	return nil
}

// stripTypstQuotedStringsAndEscapes removes double-quoted string literals and backslash-escaped
// characters so static inspection checks only executable Typst code tokens.
func stripTypstQuotedStringsAndEscapes(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inString := false
	inLineComment := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
				b.WriteByte('\n')
			}
			continue
		}
		if inString {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '"' {
				inString = false
				b.WriteByte(' ')
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			inLineComment = true
			i++
			continue
		}
		if c == '"' {
			inString = true
			continue
		}
		if c == '\\' && i+1 < len(src) {
			// Skip escaped Typst markup char (e.g. \#read is literal text, not a directive).
			b.WriteByte(' ')
			i++
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func resolveTypstBinary(configured string) (string, bool, error) {
	target := strings.TrimSpace(configured)
	if target != "" {
		if strings.ContainsAny(target, "\x00\n\r;|&$`<>()\"'") {
			return "", false, errors.New("invalid typst binary path: forbidden shell metacharacter")
		}
		for _, seg := range strings.Split(filepath.ToSlash(target), "/") {
			if seg == ".." {
				return "", false, errors.New("invalid typst binary path: path traversal rejected")
			}
		}
		resolved, err := exec.LookPath(target)
		if err != nil {
			return "", false, nil
		}
		return resolved, true, nil
	}
	resolved, err := exec.LookPath("typst")
	if err != nil {
		return "", false, nil
	}
	return resolved, true, nil
}

func compileTypstInSandbox(ctx context.Context, binPath, typSource string, opts TypstExecOptions) ([]byte, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTypstTimeout
	}
	if timeout > maxTypstTimeout {
		timeout = maxTypstTimeout
	}
	maxPDF := opts.MaxPDFBytes
	if maxPDF <= 0 {
		maxPDF = defaultTypstMaxPDFBytes
	}

	tmpDir, err := os.MkdirTemp("", "fdbase-typst-*")
	if err != nil {
		return nil, fmt.Errorf("create typst sandbox dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	inputPath := filepath.Join(tmpDir, "input.typ")
	outputPath := filepath.Join(tmpDir, "output.pdf")
	if err := os.WriteFile(inputPath, []byte(typSource), 0o600); err != nil {
		return nil, fmt.Errorf("write typst input: %w", err)
	}

	args := []string{"compile", "--root", tmpDir}
	if fontDir := strings.TrimSpace(opts.FontDir); fontDir != "" {
		cleanFontDir, err := validateSafeDirPath(fontDir)
		if err != nil {
			return nil, fmt.Errorf("invalid typst font directory: %w", err)
		}
		args = append(args, "--font-path", cleanFontDir)
	}
	args = append(args, inputPath, outputPath)

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, binPath, args...)
	cmd.Dir = tmpDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmpDir,
		"TMPDIR=" + tmpDir,
	}
	stderrBuf := &limitedBuffer{limit: 4096}
	cmd.Stderr = stderrBuf
	cmd.Stdout = io.Discard

	if err := cmd.Run(); err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("typst compile timed out after %s", timeout)
		}
		errDetail := strings.TrimSpace(stderrBuf.String())
		if errDetail != "" {
			return nil, fmt.Errorf("typst compile failed: %w (%s)", err, scrubSecrets(errDetail))
		}
		return nil, fmt.Errorf("typst compile failed: %w", err)
	}

	f, err := os.Open(outputPath)
	if err != nil {
		return nil, fmt.Errorf("open compiled pdf: %w", err)
	}
	defer func() { _ = f.Close() }()

	pdfBytes, err := io.ReadAll(io.LimitReader(f, maxPDF+1))
	if err != nil {
		return nil, fmt.Errorf("read compiled pdf: %w", err)
	}
	if int64(len(pdfBytes)) > maxPDF {
		return nil, fmt.Errorf("compiled pdf exceeds max size %d bytes", maxPDF)
	}
	if len(pdfBytes) < 5 || !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		return nil, errors.New("typst did not produce a valid PDF header")
	}
	return pdfBytes, nil
}

func validateSafeDirPath(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\n\r;|&$`") {
		return "", errors.New("forbidden character in path")
	}
	for _, seg := range strings.Split(filepath.ToSlash(raw), "/") {
		if seg == ".." {
			return "", errors.New("path traversal not allowed")
		}
	}
	clean := filepath.Clean(raw)
	st, err := os.Stat(clean)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", errors.New("path is not a directory")
	}
	return clean, nil
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len() < l.limit {
		rem := l.limit - l.buf.Len()
		if len(p) > rem {
			_, _ = l.buf.Write(p[:rem])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }

// --- Markdown -> Safe Typst Transpiler ---

func writeTypstMarkdown(b *strings.Builder, md, accentHex string) {
	normalized := strings.ReplaceAll(strings.ReplaceAll(md, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(normalized, "\n")

	for i := 0; i < len(lines); {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		if trimmed == "" {
			i++
			continue
		}

		// Fenced code block (```lang ... ```) -> #raw("...", lang: "...", block: true)
		if strings.HasPrefix(trimmed, "```") {
			lang := sanitizeTypstLang(strings.TrimSpace(strings.TrimPrefix(trimmed, "```")))
			i++
			var codeLines []string
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
				codeLines = append(codeLines, lines[i])
				i++
			}
			if i < len(lines) {
				i++ // consume closing fence
			}
			writeTypstCodeBlock(b, lang, strings.Join(codeLines, "\n"))
			continue
		}

		// CommonMark Directive callout: :::callout WARNING Title ... :::
		if m := reMarkdownDirective.FindStringSubmatch(trimmed); m != nil {
			variant := m[1]
			cTitle := strings.TrimSpace(m[2])
			i++
			var bodyLines []string
			for i < len(lines) && strings.TrimSpace(lines[i]) != ":::" {
				bodyLines = append(bodyLines, lines[i])
				i++
			}
			if i < len(lines) {
				i++
			}
			writeTypstCallout(b, variant, cTitle, strings.Join(bodyLines, "\n"))
			continue
		}

		// Horizontal rule
		if trimmed == "---" || trimmed == "***" || trimmed == "___" {
			b.WriteString("#line(length: 100%, stroke: 0.75pt + rgb(\"#E2E8F0\"))\n\n")
			i++
			continue
		}

		// ATX Heading (# .. ######)
		if level, text, ok := parseMarkdownHeading(trimmed); ok {
			fmt.Fprintf(b, "#heading(level: %d)[%s]\n\n", level, renderMarkdownInlineToTypst(text))
			i++
			continue
		}

		// GitHub / FDBase Callout: > [!NOTE] ...
		if m := reMarkdownCallout.FindStringSubmatch(trimmed); m != nil {
			variant := m[1]
			firstLine := strings.TrimSpace(m[2])
			i++
			var bodyLines []string
			if firstLine != "" {
				bodyLines = append(bodyLines, firstLine)
			}
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
				qLine := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), ">"))
				bodyLines = append(bodyLines, qLine)
				i++
			}
			writeTypstCallout(b, variant, "", strings.Join(bodyLines, "\n"))
			continue
		}

		// Blockquote (> ...)
		if strings.HasPrefix(trimmed, ">") {
			var qLines []string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
				qLines = append(qLines, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), ">")))
				i++
			}
			writeTypstBlockquote(b, strings.Join(qLines, "\n"), accentHex)
			continue
		}

		// GFM Table (header | separator | body rows)
		if strings.Contains(trimmed, "|") && i+1 < len(lines) && isMarkdownTableSeparator(lines[i+1]) {
			headers := splitMarkdownTableRow(lines[i])
			i += 2
			var rows [][]string
			for i < len(lines) {
				rTrim := strings.TrimSpace(lines[i])
				if rTrim == "" || !strings.Contains(rTrim, "|") {
					break
				}
				rows = append(rows, splitMarkdownTableRow(lines[i]))
				i++
			}
			writeTypstTable(b, headers, rows)
			continue
		}

		// Unordered list
		if reMarkdownUnordered.MatchString(line) {
			for i < len(lines) {
				m := reMarkdownUnordered.FindStringSubmatch(lines[i])
				if m == nil {
					break
				}
				fmt.Fprintf(b, "- %s\n", renderMarkdownInlineToTypst(m[1]))
				i++
			}
			b.WriteByte('\n')
			continue
		}

		// Ordered list
		if reMarkdownOrdered.MatchString(line) {
			for i < len(lines) {
				m := reMarkdownOrdered.FindStringSubmatch(lines[i])
				if m == nil {
					break
				}
				fmt.Fprintf(b, "+ %s\n", renderMarkdownInlineToTypst(m[2]))
				i++
			}
			b.WriteByte('\n')
			continue
		}

		// Standard paragraph (coalesce consecutive plain lines)
		var paraLines []string
		for i < len(lines) {
			cur := strings.TrimSpace(lines[i])
			if cur == "" ||
				strings.HasPrefix(cur, "#") ||
				strings.HasPrefix(cur, "```") ||
				strings.HasPrefix(cur, ">") ||
				strings.HasPrefix(cur, ":::") ||
				cur == "---" || cur == "***" || cur == "___" ||
				reMarkdownUnordered.MatchString(lines[i]) ||
				reMarkdownOrdered.MatchString(lines[i]) ||
				(strings.Contains(cur, "|") && i+1 < len(lines) && isMarkdownTableSeparator(lines[i+1])) {
				break
			}
			paraLines = append(paraLines, cur)
			i++
		}
		if len(paraLines) > 0 {
			b.WriteString(renderMarkdownInlineToTypst(strings.Join(paraLines, " ")))
			b.WriteString("\n\n")
		} else {
			// Guard against non-advancing lines
			b.WriteString(escapeTypstContent(trimmed))
			b.WriteString("\n\n")
			i++
		}
	}
}

// --- Document IR v2 -> Safe Typst Transpiler ---

func writeTypstIRBlocks(b *strings.Builder, blocks []TypstDocBlockIR, accentHex string) {
	for _, blk := range blocks {
		switch strings.ToLower(strings.TrimSpace(blk.Type)) {
		case "heading":
			level := 1
			if blk.Props != nil {
				if lv, err := coerceFloat64(blk.Props["level"]); err == nil && lv >= 1 && lv <= 6 {
					level = int(lv)
				}
			}
			content := renderIRInlinesToTypst(blk.Inlines, blk.Text)
			fmt.Fprintf(b, "#heading(level: %d)[%s]\n\n", level, content)

		case "paragraph":
			content := renderIRInlinesToTypst(blk.Inlines, blk.Text)
			if content != "" {
				b.WriteString(content)
				b.WriteString("\n\n")
			}

		case "list", "bullet_list", "ordered_list":
			ordered := blk.Type == "ordered_list"
			if blk.Props != nil {
				if style, ok := blk.Props["style"].(string); ok && strings.EqualFold(style, "ordered") {
					ordered = true
				}
				if ord, ok := blk.Props["ordered"].(bool); ok && ord {
					ordered = true
				}
			}
			marker := "- "
			if ordered {
				marker = "+ "
			}
			for _, item := range blk.Items {
				b.WriteString(marker)
				b.WriteString(renderMarkdownInlineToTypst(item))
				b.WriteByte('\n')
			}
			for _, child := range blk.Children {
				b.WriteString(marker)
				if child.Props != nil {
					if checked, ok := child.Props["checked"].(bool); ok {
						if checked {
							b.WriteString(`\[x\] `)
						} else {
							b.WriteString(`\[ \] `)
						}
					}
				}
				b.WriteString(renderIRInlinesToTypst(child.Inlines, child.Text))
				b.WriteByte('\n')
				if len(child.Children) > 0 {
					writeTypstIRBlocks(b, child.Children, accentHex)
				}
			}
			b.WriteByte('\n')

		case "code":
			lang := ""
			if blk.Props != nil {
				if l, ok := blk.Props["language"].(string); ok {
					lang = sanitizeTypstLang(l)
				}
			}
			codeText := blk.Text
			if codeText == "" && len(blk.Inlines) > 0 {
				var sb strings.Builder
				for _, r := range blk.Inlines {
					sb.WriteString(r.Text)
				}
				codeText = sb.String()
			}
			writeTypstCodeBlock(b, lang, codeText)

		case "table":
			if len(blk.Rows) == 0 {
				continue
			}
			hasHeader := true
			if blk.Props != nil {
				if hr, err := coerceFloat64(blk.Props["header_rows"]); err == nil && hr == 0 {
					hasHeader = false
				}
			}
			var headers []string
			var dataRows [][]string
			for rIdx, row := range blk.Rows {
				cells := make([]string, len(row.Cells))
				for cIdx, c := range row.Cells {
					cells[cIdx] = extractIRTableCellPlain(c)
				}
				if rIdx == 0 && hasHeader {
					headers = cells
				} else {
					dataRows = append(dataRows, cells)
				}
			}
			writeTypstTable(b, headers, dataRows)

		case "callout":
			variant := "NOTE"
			title := ""
			if blk.Props != nil {
				if v, ok := blk.Props["variant"].(string); ok && strings.TrimSpace(v) != "" {
					variant = v
				} else if tVal, ok := blk.Props["tone"].(string); ok && strings.TrimSpace(tVal) != "" {
					variant = tVal
				}
				if t, ok := blk.Props["title"].(string); ok {
					title = t
				}
			}
			body := blk.Text
			if body == "" && len(blk.Inlines) > 0 {
				body = extractIRPlainText(blk.Inlines)
			}
			if body == "" && len(blk.Children) > 0 {
				var parts []string
				for _, ch := range blk.Children {
					txt := ch.Text
					if txt == "" {
						txt = extractIRPlainText(ch.Inlines)
					}
					if txt != "" {
						parts = append(parts, txt)
					}
				}
				body = strings.Join(parts, "\n")
			}
			writeTypstCallout(b, variant, title, body)

		case "blockquote":
			body := blk.Text
			if body == "" {
				body = extractIRPlainText(blk.Inlines)
			}
			writeTypstBlockquote(b, body, accentHex)

		case "columns":
			if len(blk.Children) == 0 {
				continue
			}
			colCount := len(blk.Children)
			if colCount > 6 {
				colCount = 6
			}
			colSpec := make([]string, colCount)
			for i := 0; i < colCount; i++ {
				colSpec[i] = "1fr"
			}
			if blk.Props != nil {
				if ratios, ok := blk.Props["ratios"].([]any); ok && len(ratios) == colCount {
					validRatios := true
					parsed := make([]string, colCount)
					for i, rv := range ratios {
						f, err := coerceFloat64(rv)
						if err != nil || f <= 0 || f > 10 {
							validRatios = false
							break
						}
						parsed[i] = fmt.Sprintf("%.2ffr", f)
					}
					if validRatios {
						colSpec = parsed
					}
				}
			}
			fmt.Fprintf(b, "#grid(\n  columns: (%s),\n  gutter: 12pt,\n", strings.Join(colSpec, ", "))
			for i := 0; i < colCount; i++ {
				colBlk := blk.Children[i]
				var colBuf strings.Builder
				if strings.EqualFold(colBlk.Type, "column") {
					writeTypstIRBlocks(&colBuf, colBlk.Children, accentHex)
				} else {
					writeTypstIRBlocks(&colBuf, []TypstDocBlockIR{colBlk}, accentHex)
				}
				fmt.Fprintf(b, "  [\n%s  ],\n", colBuf.String())
			}
			b.WriteString(")\n\n")

		case "column":
			if len(blk.Children) > 0 {
				writeTypstIRBlocks(b, blk.Children, accentHex)
			}

		case "toggle":
			summary := blk.Text
			if blk.Props != nil {
				if s, ok := blk.Props["title"].(string); ok && strings.TrimSpace(s) != "" {
					summary = s
				} else if s, ok := blk.Props["summary"].(string); ok && strings.TrimSpace(s) != "" {
					summary = s
				}
			}
			if summary != "" {
				fmt.Fprintf(b, "#strong[%s]\n\n", escapeTypstContent(summary))
			}
			if len(blk.Children) > 0 {
				writeTypstIRBlocks(b, blk.Children, accentHex)
			}

		case "divider":
			b.WriteString("#line(length: 100%, stroke: 0.75pt + rgb(\"#E2E8F0\"))\n\n")
		}
	}
}

func extractFurnitureText(item TypstFurnitureItem) string {
	if strings.TrimSpace(item.Text) != "" {
		return strings.TrimSpace(item.Text)
	}
	return strings.TrimSpace(extractIRPlainText(item.Runs))
}

func extractIRPlainText(runs []TypstInlineRunIR) string {
	var sb strings.Builder
	for _, r := range runs {
		sb.WriteString(r.Text)
	}
	return sb.String()
}

func extractIRTableCellPlain(c TypstTableCellIR) string {
	if strings.TrimSpace(c.Text) != "" {
		return c.Text
	}
	if len(c.Inlines) > 0 {
		return extractIRPlainText(c.Inlines)
	}
	var parts []string
	for _, ch := range c.Children {
		if ch.Text != "" {
			parts = append(parts, ch.Text)
		} else if len(ch.Inlines) > 0 {
			parts = append(parts, extractIRPlainText(ch.Inlines))
		}
	}
	return strings.Join(parts, " ")
}

func renderIRInlinesToTypst(runs []TypstInlineRunIR, fallbackText string) string {
	if len(runs) == 0 {
		return renderMarkdownInlineToTypst(fallbackText)
	}
	var b strings.Builder
	for _, run := range runs {
		isCode := false
		isBold := false
		isItalic := false
		linkHref := ""
		for _, m := range run.Marks {
			switch strings.ToLower(strings.TrimSpace(m.Type)) {
			case "code":
				isCode = true
			case "bold", "strong":
				isBold = true
			case "italic", "em":
				isItalic = true
			case "link":
				if safeURL, ok := sanitizeSafeLinkURL(m.Href); ok {
					linkHref = safeURL
				}
			}
		}
		var frag string
		if isCode {
			frag = fmt.Sprintf("#raw(%s)", quoteTypstString(run.Text))
		} else {
			frag = escapeTypstContent(run.Text)
			if isBold {
				frag = fmt.Sprintf("#strong[%s]", frag)
			}
			if isItalic {
				frag = fmt.Sprintf("#emph[%s]", frag)
			}
		}
		if linkHref != "" {
			frag = fmt.Sprintf("#link(%s)[%s]", quoteTypstString(linkHref), frag)
		}
		b.WriteString(frag)
	}
	return b.String()
}

func writeTypstCodeBlock(b *strings.Builder, lang, code string) {
	b.WriteString("#block(width: 100%, fill: rgb(\"#F8FAFC\"), stroke: 0.75pt + rgb(\"#E2E8F0\"), radius: 4pt, inset: 10pt, breakable: true)[\n")
	if lang != "" {
		fmt.Fprintf(b, "  #raw(%s, lang: %s, block: true)\n", quoteTypstString(code), quoteTypstString(lang))
	} else {
		fmt.Fprintf(b, "  #raw(%s, block: true)\n", quoteTypstString(code))
	}
	b.WriteString("]\n\n")
}

func writeTypstCallout(b *strings.Builder, variant, title, body string) {
	label := strings.ToUpper(strings.TrimSpace(variant))
	accent := "1D4ED8"
	bg := "EFF6FF"
	switch label {
	case "TIP":
		accent = "059669"
		bg = "ECFDF5"
	case "IMPORTANT":
		accent = "7C3AED"
		bg = "F5F3FF"
	case "WARNING":
		accent = "D97706"
		bg = "FFFBEB"
	case "CAUTION", "DANGER":
		accent = "DC2626"
		bg = "FEF2F2"
	default:
		label = "NOTE"
	}
	heading := label
	if strings.TrimSpace(title) != "" {
		heading = label + ": " + strings.TrimSpace(title)
	}
	fmt.Fprintf(b, "#block(width: 100%%, fill: rgb(\"#%s\"), stroke: (left: 3pt + rgb(\"#%s\")), radius: (right: 4pt), inset: 10pt, breakable: true)[\n", bg, accent)
	fmt.Fprintf(b, "  #text(weight: \"bold\", fill: rgb(\"#%s\"), %s)\n", accent, quoteTypstString(heading))
	if strings.TrimSpace(body) != "" {
		b.WriteString("  #v(4pt)\n  ")
		b.WriteString(renderMarkdownInlineToTypst(body))
		b.WriteByte('\n')
	}
	b.WriteString("]\n\n")
}

func writeTypstBlockquote(b *strings.Builder, body, accentHex string) {
	fmt.Fprintf(b, "#block(width: 100%%, stroke: (left: 2.5pt + rgb(\"#%s\")), inset: (left: 10pt, top: 4pt, bottom: 4pt))[\n", accentHex)
	b.WriteString("  #text(fill: rgb(\"#374151\"))[")
	b.WriteString(renderMarkdownInlineToTypst(body))
	b.WriteString("]\n]\n\n")
}

func writeTypstTable(b *strings.Builder, headers []string, rows [][]string) {
	colCount := len(headers)
	for _, r := range rows {
		if len(r) > colCount {
			colCount = len(r)
		}
	}
	if colCount == 0 {
		return
	}
	if colCount > 32 {
		colCount = 32
	}
	fmt.Fprintf(b, "#table(\n  columns: %d,\n  stroke: 0.5pt + rgb(\"#CBD5E1\"),\n  inset: 6pt,\n  fill: (col, row) => if row == 0 { rgb(\"#F1F5F9\") } else { white },\n", colCount)
	if len(headers) > 0 {
		for c := 0; c < colCount; c++ {
			cell := ""
			if c < len(headers) {
				cell = headers[c]
			}
			fmt.Fprintf(b, "  [#strong[%s]],\n", renderMarkdownInlineToTypst(cell))
		}
	}
	for _, r := range rows {
		for c := 0; c < colCount; c++ {
			cell := ""
			if c < len(r) {
				cell = r[c]
			}
			fmt.Fprintf(b, "  [%s],\n", renderMarkdownInlineToTypst(cell))
		}
	}
	b.WriteString(")\n\n")
}

// renderMarkdownInlineToTypst safely converts inline Markdown (code, links, bold, italic) to Typst
// while escaping ALL arbitrary Typst markup/code tokens so no user input can execute Typst code.
func renderMarkdownInlineToTypst(text string) string {
	// Tokenize sequentially so inline code, links, bold, italic are rendered safely without re-escaping generated Typst.
	var out strings.Builder
	rest := text
	for len(rest) > 0 {
		// Find earliest inline construct.
		type matchKind struct {
			kind int // 1=code, 2=link, 3=bold, 4=italic
			loc  []int
		}
		var best matchKind
		check := func(kind int, re *regexp.Regexp) {
			loc := re.FindStringSubmatchIndex(rest)
			if loc == nil {
				return
			}
			if best.loc == nil || loc[0] < best.loc[0] {
				best = matchKind{kind: kind, loc: loc}
			}
		}
		check(1, reMarkdownInlineCode)
		check(2, reMarkdownLink)
		check(3, reMarkdownBold)
		check(4, reMarkdownItalic)

		if best.loc == nil {
			out.WriteString(escapeTypstContent(rest))
			break
		}
		if best.loc[0] > 0 {
			out.WriteString(escapeTypstContent(rest[:best.loc[0]]))
		}
		switch best.kind {
		case 1:
			codeVal := rest[best.loc[2]:best.loc[3]]
			fmt.Fprintf(&out, "#raw(%s)", quoteTypstString(codeVal))
		case 2:
			label := rest[best.loc[2]:best.loc[3]]
			rawURL := rest[best.loc[4]:best.loc[5]]
			if safeURL, ok := sanitizeSafeLinkURL(rawURL); ok {
				fmt.Fprintf(&out, "#link(%s)[%s]", quoteTypstString(safeURL), escapeTypstContent(label))
			} else {
				out.WriteString(escapeTypstContent(label))
			}
		case 3:
			inner := rest[best.loc[2]:best.loc[3]]
			fmt.Fprintf(&out, "#strong[%s]", escapeTypstContent(inner))
		case 4:
			inner := rest[best.loc[2]:best.loc[3]]
			fmt.Fprintf(&out, "#emph[%s]", escapeTypstContent(inner))
		}
		rest = rest[best.loc[1]:]
	}
	return out.String()
}

// escapeTypstContent escapes every Typst markup/code active character so arbitrary user text
// is rendered strictly as inert literal content and can never invoke Typst functions or directives.
func escapeTypstContent(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		if r == 0 || (r < 0x20 && r != '\n' && r != '\t') {
			continue
		}
		switch r {
		case '\\', '#', '$', '*', '_', '`', '<', '>', '@', '=', '-', '+', '/', '[', ']', '{', '}', '(', ')', '~', '"', '\'':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(" \\\n")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// quoteTypstString wraps s in a Typst double-quoted string literal with full escaping.
func quoteTypstString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	b.WriteByte('"')
	for _, r := range s {
		if r == 0 {
			continue
		}
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r >= 0x20 {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func normalizeTypstPaper(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "us-letter", "letter":
		return "us-letter"
	case "a5":
		return "a5"
	default:
		return "a4"
	}
}

func sanitizeTypstLang(raw string) string {
	s := reTypstLangSanitize.ReplaceAllString(strings.TrimSpace(raw), "")
	if len(s) > 32 {
		s = s[:32]
	}
	return s
}

func sanitizeTypstFont(raw string) string {
	s := reTypstFontSanitize.ReplaceAllString(strings.TrimSpace(raw), "")
	if len(s) > 64 {
		s = s[:64]
	}
	return strings.TrimSpace(s)
}

func sanitizeSafeLinkURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "mailto":
		return u.String(), true
	default:
		return "", false
	}
}

func parseMarkdownHeading(line string) (int, string, bool) {
	level := 0
	for level < len(line) && level < 6 && line[level] == '#' {
		level++
	}
	if level == 0 || level >= len(line) || line[level] != ' ' {
		return 0, "", false
	}
	return level, strings.TrimSpace(line[level+1:]), true
}

func isMarkdownTableSeparator(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.Contains(trimmed, "-") || !strings.Contains(trimmed, "|") {
		return false
	}
	parts := splitMarkdownTableRow(trimmed)
	if len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		clean := strings.TrimSpace(p)
		if clean == "" {
			return false
		}
		for _, r := range clean {
			if r != '-' && r != ':' && r != ' ' {
				return false
			}
		}
	}
	return true
}

func splitMarkdownTableRow(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	rawParts := strings.Split(s, "|")
	out := make([]string, len(rawParts))
	for i, p := range rawParts {
		out[i] = strings.TrimSpace(p)
	}
	return out
}
