package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

const (
	EngineAuto    = "auto"
	EngineXberg   = "xberg"
	EngineDocling = "docling"

	docIRSchemaV2 = "fdb.docir/v2"
)

// SidecarEngineHealth reports health and latency for one Tier-3 parsing engine.
type SidecarEngineHealth struct {
	Engine     string `json:"engine"`
	License    string `json:"license"`
	Configured bool   `json:"configured"`
	Healthy    bool   `json:"healthy"`
	Endpoint   string `json:"endpoint,omitempty"`
	LatencyMS  int64  `json:"latency_ms,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ParseDocumentOptions carries engine routing & quality preferences.
type ParseDocumentOptions struct {
	Engine        string // "auto" | "xberg" | "docling"
	PreferTables  bool
	EnableOCR     bool
	Language      string
	ReferenceText string // Optional coarse text for ADR-0007 numeric integrity cross-check
}

// --- fdb.docir/v2 Document IR Envelope ---

// DocOriginIR records immutable provenance for parsed Tier-3 documents.
type DocOriginIR struct {
	Filename     string `json:"filename"`
	MimeType     string `json:"mime_type"`
	SHA256       string `json:"sha256"`
	SourceSystem string `json:"source_system"`
	Tier         string `json:"tier"`
	Engine       string `json:"engine"`
}

// DocMetaIR represents fdb.docir/v2 doc_meta.
type DocMetaIR struct {
	Title    string      `json:"title,omitempty"`
	Language string      `json:"language,omitempty"`
	Origin   DocOriginIR `json:"origin"`
}

// DocInlineRunIR represents an inline run in fdb.docir/v2.
type DocInlineRunIR struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// DocTableCellIR represents a table cell in fdb.docir/v2.
type DocTableCellIR struct {
	Text    string           `json:"text"`
	Inlines []DocInlineRunIR `json:"inlines,omitempty"`
}

// DocTableRowIR represents a table row in fdb.docir/v2.
type DocTableRowIR struct {
	Cells []DocTableCellIR `json:"cells"`
}

// DocBlockIR represents a single block in fdb.docir/v2 Document modality.
type DocBlockIR struct {
	ID      string           `json:"id"`
	Type    string           `json:"type"` // heading | paragraph | list | table | code | blockquote | divider
	Props   map[string]any   `json:"props,omitempty"`
	Text    string           `json:"text,omitempty"`
	Inlines []DocInlineRunIR `json:"inlines,omitempty"`
	Items   []string         `json:"items,omitempty"`
	Rows    []DocTableRowIR  `json:"rows,omitempty"`
}

// DocBodyIR holds the top-level block list in fdb.docir/v2.
type DocBodyIR struct {
	Blocks []DocBlockIR `json:"blocks"`
}

// DocIREnvelopeV2 is the unified fdb.docir/v2 envelope emitted by ext-office-refinery-pro.
type DocIREnvelopeV2 struct {
	Schema      string         `json:"schema"`
	Modality    string         `json:"modality"`
	DocMeta     DocMetaIR      `json:"doc_meta"`
	Body        DocBodyIR      `json:"body"`
	Passthrough map[string]any `json:"passthrough,omitempty"`
}

// ParsedDocumentResult is the complete output of refinery_pro.parse_document.
type ParsedDocumentResult struct {
	Engine            string                 `json:"engine"`
	FallbackUsed      bool                   `json:"fallback_used,omitempty"`
	Filename          string                 `json:"filename"`
	SHA256            string                 `json:"sha256"`
	SizeBytes         int                    `json:"size_bytes"`
	PageCount         int                    `json:"page_count"`
	TableCount        int                    `json:"table_count"`
	DurationMS        int64                  `json:"duration_ms"`
	DocIR             *DocIREnvelopeV2       `json:"doc_ir"`
	FDBDocMarkdown    string                 `json:"fdbdoc_markdown"`
	NumericIntegrity  NumericIntegrityReport `json:"numeric_integrity"`
}

type rawSidecarExtract struct {
	Engine    string
	Markdown  string
	RawText   string
	Tables    [][][]string
	PageCount int
	Metadata  map[string]any
}

// SidecarRouter manages validated HTTP clients for Kreuzberg/Xberg (MIT) and IBM Docling (MIT).
type SidecarRouter struct {
	defaultEngine    string
	xbergURL         *url.URL
	xbergToken       string
	doclingURL       *url.URL
	doclingToken     string
	allowedHosts     map[string]struct{}
	maxResponseBytes int64
	httpClient       *http.Client
}

// SidecarRouterConfig configures the Tier-3 sidecar adapters.
type SidecarRouterConfig struct {
	DefaultEngine    string
	XbergURL         string
	XbergToken       string
	DoclingURL       string
	DoclingToken     string
	AllowedHosts     map[string]struct{}
	MaxResponseBytes int64
	HTTPClient       *http.Client
}

// NewSidecarRouter validates sidecar endpoints against SSRF / zero-egress rules and builds a router.
func NewSidecarRouter(cfg SidecarRouterConfig) (*SidecarRouter, error) {
	defaultEng := strings.ToLower(strings.TrimSpace(cfg.DefaultEngine))
	if defaultEng == "" {
		defaultEng = EngineAuto
	}
	switch defaultEng {
	case EngineAuto, EngineXberg, EngineDocling:
	default:
		return nil, fmt.Errorf("invalid default_engine %q: must be auto, xberg, or docling", cfg.DefaultEngine)
	}

	hosts := cfg.AllowedHosts
	if hosts == nil {
		hosts = parseHostAllowlist("")
	}

	var xURL, dURL *url.URL
	var err error
	if strings.TrimSpace(cfg.XbergURL) != "" {
		xURL, err = validateSidecarURL(cfg.XbergURL, "xberg_url", hosts)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(cfg.DoclingURL) != "" {
		dURL, err = validateSidecarURL(cfg.DoclingURL, "docling_url", hosts)
		if err != nil {
			return nil, err
		}
	}

	maxResp := cfg.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = defaultMaxResponseBytes
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = newHardenedSidecarHTTPClient(defaultRequestTimeout, nil)
	}

	return &SidecarRouter{
		defaultEngine:    defaultEng,
		xbergURL:         xURL,
		xbergToken:       strings.TrimSpace(cfg.XbergToken),
		doclingURL:       dURL,
		doclingToken:     strings.TrimSpace(cfg.DoclingToken),
		allowedHosts:     hosts,
		maxResponseBytes: maxResp,
		httpClient:       hc,
	}, nil
}

// Health probes both configured Tier-3 sidecar engines concurrently/sequentially with short timeouts.
func (r *SidecarRouter) Health(ctx context.Context) []SidecarEngineHealth {
	out := make([]SidecarEngineHealth, 0, 2)
	out = append(out, r.probeEngine(ctx, EngineXberg, "MIT", r.xbergURL, r.xbergToken, "/health"))
	out = append(out, r.probeEngine(ctx, EngineDocling, "MIT", r.doclingURL, r.doclingToken, "/health"))
	return out
}

func (r *SidecarRouter) probeEngine(ctx context.Context, name, license string, base *url.URL, token, path string) SidecarEngineHealth {
	st := SidecarEngineHealth{
		Engine:     name,
		License:    license,
		Configured: base != nil,
	}
	if base == nil {
		return st
	}
	target := strings.TrimRight(base.String(), "/") + path
	st.Endpoint = base.Scheme + "://" + base.Host

	probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	start := time.Now()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, target, nil)
	if err != nil {
		st.Error = scrubSecrets(err.Error(), token)
		return st
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := r.httpClient.Do(req)
	st.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		st.Error = scrubSecrets(err.Error(), token)
		return st
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		st.Healthy = true
		return st
	}
	st.Error = fmt.Sprintf("health probe returned HTTP %d", resp.StatusCode)
	return st
}

// Parse routes a document to Xberg or Docling, normalizes the response to fdb.docir/v2 + .fdbdoc.md,
// and runs ADR-0007 deterministic numeric zero-tampering verification.
func (r *SidecarRouter) Parse(ctx context.Context, filename string, docBytes []byte, opts ParseDocumentOptions) (*ParsedDocumentResult, error) {
	if len(docBytes) == 0 {
		return nil, errors.New("empty document payload")
	}
	ext, err := validateSupportedExtension(filename)
	if err != nil {
		return nil, err
	}
	cleanName := sanitizeFilename(filename, ext)
	enginePref := strings.ToLower(strings.TrimSpace(opts.Engine))
	if enginePref == "" {
		enginePref = r.defaultEngine
	}

	order, err := r.resolveEngineOrder(enginePref, ext, opts.PreferTables)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	var extracted *rawSidecarExtract
	var lastErr error
	fallbackUsed := false

	for idx, eng := range order {
		switch eng {
		case EngineXberg:
			extracted, err = r.callXberg(ctx, cleanName, docBytes, opts)
		case EngineDocling:
			extracted, err = r.callDocling(ctx, cleanName, docBytes, opts)
		}
		if err == nil {
			if idx > 0 {
				fallbackUsed = true
			}
			break
		}
		lastErr = fmt.Errorf("%s: %w", eng, err)
	}
	if extracted == nil {
		return nil, fmt.Errorf("all tier-3 sidecar engines failed: %w", lastErr)
	}

	docHash := sha256Hex(docBytes)
	env := NormalizeToDocIRv2(cleanName, ext, docHash, extracted)
	fdbdocMD := RenderFDBDocMarkdown(env)

	// ADR-0007 deterministic numeric zero-tampering check:
	// Compare caller-provided coarse reference text (if supplied) or sidecar raw text against
	// the normalized .fdbdoc.md output.
	refSource := strings.TrimSpace(opts.ReferenceText)
	if refSource == "" {
		refSource = extracted.RawText
	}
	if refSource == "" {
		refSource = extracted.Markdown
	}
	numReport := VerifyNumericIntegrity(refSource, fdbdocMD)

	tableCount := 0
	for _, blk := range env.Body.Blocks {
		if blk.Type == "table" {
			tableCount++
		}
	}
	if len(extracted.Tables) > tableCount {
		tableCount = len(extracted.Tables)
	}

	return &ParsedDocumentResult{
		Engine:           extracted.Engine,
		FallbackUsed:     fallbackUsed,
		Filename:         cleanName,
		SHA256:           docHash,
		SizeBytes:        len(docBytes),
		PageCount:        extracted.PageCount,
		TableCount:       tableCount,
		DurationMS:       time.Since(start).Milliseconds(),
		DocIR:            env,
		FDBDocMarkdown:   fdbdocMD,
		NumericIntegrity: numReport,
	}, nil
}

func (r *SidecarRouter) resolveEngineOrder(enginePref, ext string, preferTables bool) ([]string, error) {
	switch enginePref {
	case EngineXberg:
		if r.xbergURL == nil {
			return nil, errors.New("xberg engine requested but xberg_url is not configured")
		}
		return []string{EngineXberg}, nil
	case EngineDocling:
		if r.doclingURL == nil {
			return nil, errors.New("docling engine requested but docling_url is not configured")
		}
		return []string{EngineDocling}, nil
	case EngineAuto:
		preferDocling := preferTables || ext == ".xlsx" || ext == ".xls" || ext == ".xlsm" || ext == ".ods" || ext == ".csv"
		var order []string
		if preferDocling {
			if r.doclingURL != nil {
				order = append(order, EngineDocling)
			}
			if r.xbergURL != nil {
				order = append(order, EngineXberg)
			}
		} else {
			if r.xbergURL != nil {
				order = append(order, EngineXberg)
			}
			if r.doclingURL != nil {
				order = append(order, EngineDocling)
			}
		}
		if len(order) == 0 {
			return nil, errors.New("no tier-3 parsing sidecar configured (set xberg_url and/or docling_url)")
		}
		return order, nil
	default:
		return nil, fmt.Errorf("unsupported engine %q: must be auto, xberg, or docling", enginePref)
	}
}

// callXberg sends a multipart upload to Kreuzberg/Xberg (MIT) POST /extract.
func (r *SidecarRouter) callXberg(ctx context.Context, filename string, docBytes []byte, opts ParseDocumentOptions) (*rawSidecarExtract, error) {
	if _, err := validateSidecarURL(r.xbergURL.String(), "xberg_url", r.allowedHosts); err != nil {
		return nil, err
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("files", filename)
	if err != nil {
		return nil, fmt.Errorf("create xberg multipart file: %w", err)
	}
	if _, err := fw.Write(docBytes); err != nil {
		return nil, fmt.Errorf("write xberg multipart file: %w", err)
	}
	_ = mw.WriteField("output_format", "markdown")
	if opts.EnableOCR {
		_ = mw.WriteField("ocr_enabled", "true")
	}
	if strings.TrimSpace(opts.Language) != "" {
		_ = mw.WriteField("language", strings.TrimSpace(opts.Language))
	}
	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("finalize xberg multipart: %w", err)
	}

	target := strings.TrimRight(r.xbergURL.String(), "/") + "/extract"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, &body)
	if err != nil {
		return nil, fmt.Errorf("build xberg request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	if r.xbergToken != "" {
		req.Header.Set("Authorization", "Bearer "+r.xbergToken)
	}

	respBytes, err := r.doLimitedRequest(req, r.xbergToken, "xberg")
	if err != nil {
		return nil, err
	}

	return parseXbergResponse(respBytes)
}

type xbergItemResponse struct {
	Content  string         `json:"content"`
	Markdown string         `json:"markdown"`
	Text     string         `json:"text"`
	Pages    int            `json:"page_count"`
	Metadata map[string]any `json:"metadata"`
	Tables   []struct {
		Cells    [][]string `json:"cells"`
		Markdown string     `json:"markdown"`
	} `json:"tables"`
}

func parseXbergResponse(raw []byte) (*rawSidecarExtract, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("xberg returned empty body")
	}

	var item xbergItemResponse
	if trimmed[0] == '[' {
		var items []xbergItemResponse
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("decode xberg array response: %w", err)
		}
		if len(items) == 0 {
			return nil, errors.New("xberg returned empty result list")
		}
		item = items[0]
	} else {
		if err := json.Unmarshal(trimmed, &item); err != nil {
			return nil, fmt.Errorf("decode xberg object response: %w", err)
		}
	}

	md := strings.TrimSpace(item.Markdown)
	if md == "" {
		md = strings.TrimSpace(item.Content)
	}
	if md == "" {
		md = strings.TrimSpace(item.Text)
	}
	rawText := strings.TrimSpace(item.Text)
	if rawText == "" {
		rawText = strings.TrimSpace(item.Content)
	}
	if rawText == "" {
		rawText = md
	}

	var tables [][][]string
	for _, tbl := range item.Tables {
		if len(tbl.Cells) > 0 {
			tables = append(tables, tbl.Cells)
		}
	}
	pageCount := item.Pages
	if pageCount <= 0 && item.Metadata != nil {
		if v, ok := item.Metadata["page_count"].(float64); ok && v > 0 {
			pageCount = int(v)
		} else if v, ok := item.Metadata["pages"].(float64); ok && v > 0 {
			pageCount = int(v)
		}
	}
	if pageCount <= 0 {
		pageCount = 1
	}

	return &rawSidecarExtract{
		Engine:    EngineXberg,
		Markdown:  md,
		RawText:   rawText,
		Tables:    tables,
		PageCount: pageCount,
		Metadata:  item.Metadata,
	}, nil
}

// callDocling sends a multipart upload to IBM Docling Serve (MIT) POST /v1/convert/file.
func (r *SidecarRouter) callDocling(ctx context.Context, filename string, docBytes []byte, opts ParseDocumentOptions) (*rawSidecarExtract, error) {
	if _, err := validateSidecarURL(r.doclingURL.String(), "docling_url", r.allowedHosts); err != nil {
		return nil, err
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("files", filename)
	if err != nil {
		return nil, fmt.Errorf("create docling multipart file: %w", err)
	}
	if _, err := fw.Write(docBytes); err != nil {
		return nil, fmt.Errorf("write docling multipart file: %w", err)
	}
	_ = mw.WriteField("to_formats", "md")
	_ = mw.WriteField("to_formats", "json")
	_ = mw.WriteField("table_mode", "accurate")
	if opts.EnableOCR {
		_ = mw.WriteField("do_ocr", "true")
	}
	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("finalize docling multipart: %w", err)
	}

	target := strings.TrimRight(r.doclingURL.String(), "/") + "/v1/convert/file"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, &body)
	if err != nil {
		return nil, fmt.Errorf("build docling request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	if r.doclingToken != "" {
		req.Header.Set("Authorization", "Bearer "+r.doclingToken)
	}

	respBytes, err := r.doLimitedRequest(req, r.doclingToken, "docling")
	if err != nil {
		return nil, err
	}

	return parseDoclingResponse(respBytes)
}

type doclingServeResponse struct {
	Status   string `json:"status"`
	Document struct {
		Filename    string         `json:"filename"`
		MDContent   string         `json:"md_content"`
		TextContent string         `json:"text_content"`
		JSONContent map[string]any `json:"json_content"`
	} `json:"document"`
	Errors []any `json:"errors"`
}

func parseDoclingResponse(raw []byte) (*rawSidecarExtract, error) {
	var resp doclingServeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode docling response: %w", err)
	}
	if strings.EqualFold(resp.Status, "failure") || strings.EqualFold(resp.Status, "error") {
		return nil, fmt.Errorf("docling conversion failed with status %q", resp.Status)
	}
	md := strings.TrimSpace(resp.Document.MDContent)
	txt := strings.TrimSpace(resp.Document.TextContent)
	if md == "" {
		md = txt
	}
	if txt == "" {
		txt = md
	}
	if md == "" {
		return nil, errors.New("docling returned empty document content")
	}

	pageCount := 1
	if resp.Document.JSONContent != nil {
		if pages, ok := resp.Document.JSONContent["pages"].(map[string]any); ok && len(pages) > 0 {
			pageCount = len(pages)
		} else if pagesArr, ok := resp.Document.JSONContent["pages"].([]any); ok && len(pagesArr) > 0 {
			pageCount = len(pagesArr)
		}
	}

	return &rawSidecarExtract{
		Engine:    EngineDocling,
		Markdown:  md,
		RawText:   txt,
		PageCount: pageCount,
		Metadata:  resp.Document.JSONContent,
	}, nil
}

func (r *SidecarRouter) doLimitedRequest(req *http.Request, secret, label string) ([]byte, error) {
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secret))
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, r.maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s response: %s", label, scrubSecrets(err.Error(), secret))
	}
	if int64(len(data)) > r.maxResponseBytes {
		return nil, fmt.Errorf("%w: %s response exceeds max %d bytes", ErrSizeLimitExceeded, label, r.maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s returned HTTP %d: %s", label, resp.StatusCode, scrubSecrets(string(data), secret))
	}
	return data, nil
}

// --- Normalization to fdb.docir/v2 + .fdbdoc.md ---

// NormalizeToDocIRv2 parses extracted Markdown/tables from Xberg or Docling into a deterministic
// fdb.docir/v2 Document IR envelope with stable content-derived block IDs.
func NormalizeToDocIRv2(filename, ext, sha256Digest string, raw *rawSidecarExtract) *DocIREnvelopeV2 {
	blocks := parseMarkdownToDocIRBlocks(raw.Markdown)

	// If sidecar supplied structured tables not already rendered as GFM tables in Markdown, append them.
	hasTableBlock := false
	for _, b := range blocks {
		if b.Type == "table" {
			hasTableBlock = true
			break
		}
	}
	if !hasTableBlock && len(raw.Tables) > 0 {
		for idx, tbl := range raw.Tables {
			rows := make([]DocTableRowIR, 0, len(tbl))
			for _, r := range tbl {
				cells := make([]DocTableCellIR, 0, len(r))
				for _, c := range r {
					cells = append(cells, DocTableCellIR{
						Text:    c,
						Inlines: []DocInlineRunIR{{Kind: "text", Text: c}},
					})
				}
				rows = append(rows, DocTableRowIR{Cells: cells})
			}
			blocks = append(blocks, DocBlockIR{
				ID:    stableBlockID("table", idx, fmt.Sprintf("%d", len(rows))),
				Type:  "table",
				Props: map[string]any{"header_rows": 1},
				Rows:  rows,
			})
		}
	}

	title := strings.TrimSuffix(filename, filepath.Ext(filename))
	for _, b := range blocks {
		if b.Type == "heading" && strings.TrimSpace(b.Text) != "" {
			title = strings.TrimSpace(b.Text)
			break
		}
	}

	pass := map[string]any{
		"page_count":  raw.PageCount,
		"table_count": len(raw.Tables),
		"engine":      raw.Engine,
	}
	if len(raw.Metadata) > 0 {
		pass["engine_metadata"] = raw.Metadata
	}

	return &DocIREnvelopeV2{
		Schema:   docIRSchemaV2,
		Modality: "document",
		DocMeta: DocMetaIR{
			Title: title,
			Origin: DocOriginIR{
				Filename:     filename,
				MimeType:     mimeTypeForExt(ext),
				SHA256:       sha256Digest,
				SourceSystem: "ext-office-refinery-pro",
				Tier:         "tier3_sidecar",
				Engine:       raw.Engine,
			},
		},
		Body: DocBodyIR{
			Blocks: blocks,
		},
		Passthrough: pass,
	}
}

func parseMarkdownToDocIRBlocks(md string) []DocBlockIR {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	blocks := make([]DocBlockIR, 0, 16)
	idx := 0

	for i := 0; i < len(lines); {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			i++
			continue
		}

		// Fenced code block
		if strings.HasPrefix(trimmed, "```") {
			lang := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
			i++
			var codeLines []string
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
				codeLines = append(codeLines, lines[i])
				i++
			}
			if i < len(lines) {
				i++
			}
			txt := strings.Join(codeLines, "\n")
			blocks = append(blocks, DocBlockIR{
				ID:    stableBlockID("code", idx, txt),
				Type:  "code",
				Props: map[string]any{"language": lang},
				Text:  txt,
			})
			idx++
			continue
		}

		// ATX Heading
		if level, text, ok := parseATXHeading(trimmed); ok {
			blocks = append(blocks, DocBlockIR{
				ID:      stableBlockID("heading", idx, text),
				Type:    "heading",
				Props:   map[string]any{"level": level},
				Text:    text,
				Inlines: []DocInlineRunIR{{Kind: "text", Text: text}},
			})
			idx++
			i++
			continue
		}

		// Horizontal rule
		if trimmed == "---" || trimmed == "***" || trimmed == "___" {
			blocks = append(blocks, DocBlockIR{
				ID:   stableBlockID("divider", idx, "---"),
				Type: "divider",
			})
			idx++
			i++
			continue
		}

		// GFM Table
		if strings.Contains(trimmed, "|") && i+1 < len(lines) && isGFMTableSeparator(lines[i+1]) {
			headerCells := splitGFMRow(trimmed)
			rows := []DocTableRowIR{makeTableRow(headerCells)}
			i += 2
			for i < len(lines) {
				rTrim := strings.TrimSpace(lines[i])
				if rTrim == "" || !strings.Contains(rTrim, "|") {
					break
				}
				rows = append(rows, makeTableRow(splitGFMRow(rTrim)))
				i++
			}
			blocks = append(blocks, DocBlockIR{
				ID:    stableBlockID("table", idx, strings.Join(headerCells, "|")),
				Type:  "table",
				Props: map[string]any{"header_rows": 1},
				Rows:  rows,
			})
			idx++
			continue
		}

		// Blockquote
		if strings.HasPrefix(trimmed, ">") {
			var qLines []string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
				qLines = append(qLines, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), ">")))
				i++
			}
			txt := strings.Join(qLines, "\n")
			blocks = append(blocks, DocBlockIR{
				ID:      stableBlockID("blockquote", idx, txt),
				Type:    "blockquote",
				Text:    txt,
				Inlines: []DocInlineRunIR{{Kind: "text", Text: txt}},
			})
			idx++
			continue
		}

		// Bullet / Ordered list
		if item, ordered, ok := parseListLine(trimmed); ok {
			items := []string{item}
			i++
			for i < len(lines) {
				nextTrim := strings.TrimSpace(lines[i])
				nextItem, nextOrdered, nextOK := parseListLine(nextTrim)
				if !nextOK || nextOrdered != ordered {
					break
				}
				items = append(items, nextItem)
				i++
			}
			blocks = append(blocks, DocBlockIR{
				ID:    stableBlockID("list", idx, strings.Join(items, "\n")),
				Type:  "list",
				Props: map[string]any{"ordered": ordered},
				Items: items,
			})
			idx++
			continue
		}

		// Paragraph (coalesce contiguous plain lines)
		var pLines []string
		for i < len(lines) {
			cur := strings.TrimSpace(lines[i])
			if cur == "" || strings.HasPrefix(cur, "```") || strings.HasPrefix(cur, ">") || cur == "---" {
				break
			}
			if _, _, ok := parseATXHeading(cur); ok {
				break
			}
			if _, _, ok := parseListLine(cur); ok {
				break
			}
			if strings.Contains(cur, "|") && i+1 < len(lines) && isGFMTableSeparator(lines[i+1]) {
				break
			}
			pLines = append(pLines, cur)
			i++
		}
		txt := strings.Join(pLines, " ")
		blocks = append(blocks, DocBlockIR{
			ID:      stableBlockID("paragraph", idx, txt),
			Type:    "paragraph",
			Text:    txt,
			Inlines: []DocInlineRunIR{{Kind: "text", Text: txt}},
		})
		idx++
	}
	return blocks
}

// RenderFDBDocMarkdown serializes an fdb.docir/v2 envelope into Block-Anchored GFM (.fdbdoc.md).
func RenderFDBDocMarkdown(env *DocIREnvelopeV2) string {
	var b strings.Builder
	b.Grow(4096)

	// Minimal YAML frontmatter recording fdb.docir/v2 provenance.
	b.WriteString("---\n")
	fmt.Fprintf(&b, "schema: %s\n", env.Schema)
	fmt.Fprintf(&b, "title: %q\n", env.DocMeta.Title)
	fmt.Fprintf(&b, "source_filename: %q\n", env.DocMeta.Origin.Filename)
	fmt.Fprintf(&b, "source_sha256: %q\n", env.DocMeta.Origin.SHA256)
	fmt.Fprintf(&b, "engine: %s\n", env.DocMeta.Origin.Engine)
	b.WriteString("---\n\n")

	for _, blk := range env.Body.Blocks {
		fmt.Fprintf(&b, "<!-- #%s -->\n", blk.ID)
		switch blk.Type {
		case "heading":
			lvl := 1
			if v, ok := blk.Props["level"].(int); ok && v >= 1 && v <= 6 {
				lvl = v
			}
			fmt.Fprintf(&b, "%s %s\n\n", strings.Repeat("#", lvl), blk.Text)
		case "paragraph":
			fmt.Fprintf(&b, "%s\n\n", blk.Text)
		case "list":
			ordered, _ := blk.Props["ordered"].(bool)
			for i, item := range blk.Items {
				if ordered {
					fmt.Fprintf(&b, "%d. %s\n", i+1, item)
				} else {
					fmt.Fprintf(&b, "- %s\n", item)
				}
			}
			b.WriteByte('\n')
		case "blockquote":
			for _, l := range strings.Split(blk.Text, "\n") {
				fmt.Fprintf(&b, "> %s\n", l)
			}
			b.WriteByte('\n')
		case "code":
			lang, _ := blk.Props["language"].(string)
			fmt.Fprintf(&b, "```%s\n%s\n```\n\n", lang, blk.Text)
		case "divider":
			b.WriteString("---\n\n")
		case "table":
			if len(blk.Rows) > 0 {
				writeGFMTableRow(&b, blk.Rows[0])
				sep := make([]string, len(blk.Rows[0].Cells))
				for i := range sep {
					sep[i] = "---"
				}
				fmt.Fprintf(&b, "| %s |\n", strings.Join(sep, " | "))
				for _, r := range blk.Rows[1:] {
					writeGFMTableRow(&b, r)
				}
				b.WriteByte('\n')
			}
		}
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func writeGFMTableRow(b *strings.Builder, row DocTableRowIR) {
	cells := make([]string, len(row.Cells))
	for i, c := range row.Cells {
		cells[i] = strings.ReplaceAll(strings.TrimSpace(c.Text), "|", `\|`)
	}
	fmt.Fprintf(b, "| %s |\n", strings.Join(cells, " | "))
}

func stableBlockID(kind string, idx int, content string) string {
	h := sha256Hex([]byte(fmt.Sprintf("%s:%d:%s", kind, idx, content)))
	return "blk_" + h[:10]
}

func parseATXHeading(line string) (int, string, bool) {
	lvl := 0
	for lvl < len(line) && lvl < 6 && line[lvl] == '#' {
		lvl++
	}
	if lvl == 0 || lvl >= len(line) || line[lvl] != ' ' {
		return 0, "", false
	}
	return lvl, strings.TrimSpace(line[lvl+1:]), true
}

func parseListLine(line string) (string, bool, bool) {
	if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") || strings.HasPrefix(line, "+ ") {
		return strings.TrimSpace(line[2:]), false, true
	}
	dot := strings.Index(line, ". ")
	if dot > 0 && dot <= 4 {
		allDigits := true
		for i := 0; i < dot; i++ {
			if line[i] < '0' || line[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return strings.TrimSpace(line[dot+2:]), true, true
		}
	}
	return "", false, false
}

func isGFMTableSeparator(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.Contains(trimmed, "|") || !strings.Contains(trimmed, "-") {
		return false
	}
	parts := splitGFMRow(trimmed)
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

func splitGFMRow(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	raw := strings.Split(s, "|")
	out := make([]string, len(raw))
	for i, c := range raw {
		out[i] = strings.TrimSpace(c)
	}
	return out
}

func makeTableRow(cells []string) DocTableRowIR {
	out := make([]DocTableCellIR, len(cells))
	for i, c := range cells {
		out[i] = DocTableCellIR{
			Text:    c,
			Inlines: []DocInlineRunIR{{Kind: "text", Text: c}},
		}
	}
	return DocTableRowIR{Cells: out}
}

func mimeTypeForExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".pdf":
		return "application/pdf"
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".tiff", ".tif":
		return "image/tiff"
	case ".html", ".htm":
		return "text/html"
	case ".csv":
		return "text/csv"
	case ".md":
		return "text/markdown"
	default:
		return "application/octet-stream"
	}
}
