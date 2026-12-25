package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	ToolNotionImportZip = "notion.import_zip"

	defaultNotionMaxZipArchiveBytes      int64   = 50 << 20  // 50 MiB compressed
	defaultNotionMaxZipUncompressedBytes int64   = 100 << 20 // 100 MiB total decompressed
	defaultNotionMaxZipEntryBytes        int64   = 20 << 20  // 20 MiB single file
	defaultNotionMaxZipEntries           int     = 2000
	defaultNotionMaxZipRatio             float64 = 100.0
	defaultNotionMinRatioCheckBytes      int64   = 4096
	maxNotionZipNestingDepth             int     = 2
	maxNotionCSVInlineRows               int     = 500
	maxNotionCSVTypeSampleRows           int     = 50
)

var (
	// ErrNotionZipSecurity signals a ZIP rejected by Zip-Slip, Zip-Bomb, or symlink guardrails.
	ErrNotionZipSecurity = errors.New("notion zip rejected by security guardrail")

	reNotionHexSuffix = regexp.MustCompile(`^(.+?)\s+([0-9a-fA-F]{32})$`)
	reEmailBasic      = regexp.MustCompile(`^[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}$`)
)

func notionImportZipToolSpec(slug string) extsdk.ToolSpec {
	return extsdk.ToolSpec{
		Name:           ToolNotionImportZip,
		Title:          "Import Notion Export ZIP",
		Description:    "Safely unpack a Notion Markdown & CSV export ZIP offline: guards against Zip-Slip/Zip-Bomb/symlinks, strips 32-char hex IDs with collision disambiguation, rewrites URL-encoded relative links & backlinks, and detects CSV databases with inferred schemas for ext-tables.",
		PluginSlug:     slug,
		RiskLevel:      extsdk.RiskL0,
		ReadOnly:       true,
		RequiredScopes: []string{"space:read"},
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"zip_base64"},
			"properties": map[string]any{
				"zip_base64": map[string]any{
					"type":        "string",
					"description": "Base64-encoded Notion Markdown & CSV export ZIP archive.",
				},
				"space_slug": map[string]any{
					"type":        "string",
					"description": "Optional FDBase space slug for target metadata.",
				},
				"max_uncompressed_bytes": map[string]any{
					"type":        "integer",
					"description": "Optional tighter total uncompressed byte limit (capped at 100 MiB).",
				},
				"max_compression_ratio": map[string]any{
					"type":        "number",
					"description": "Optional tighter compression ratio limit (capped at 100.0).",
				},
				"max_entries": map[string]any{
					"type":        "integer",
					"description": "Optional tighter max file entry limit (capped at 2000).",
				},
			},
		},
	}
}

// NotionImportZipInput defines arguments for the notion.import_zip tool.
type NotionImportZipInput struct {
	ZipBase64            string  `json:"zip_base64"`
	SpaceSlug            string  `json:"space_slug,omitempty"`
	MaxUncompressedBytes int64   `json:"max_uncompressed_bytes,omitempty"`
	MaxCompressionRatio  float64 `json:"max_compression_ratio,omitempty"`
	MaxEntries           int     `json:"max_entries,omitempty"`
}

// NotionZipLimits configures safety bounds for ZIP extraction.
type NotionZipLimits struct {
	MaxArchiveBytes           int64
	MaxTotalUncompressedBytes int64
	MaxEntryBytes             int64
	MaxEntries                int
	MaxCompressionRatio       float64
	MinRatioCheckBytes        int64
}

func (l NotionZipLimits) normalized() NotionZipLimits {
	if l.MaxArchiveBytes <= 0 || l.MaxArchiveBytes > defaultNotionMaxZipArchiveBytes {
		l.MaxArchiveBytes = defaultNotionMaxZipArchiveBytes
	}
	if l.MaxTotalUncompressedBytes <= 0 || l.MaxTotalUncompressedBytes > defaultNotionMaxZipUncompressedBytes {
		l.MaxTotalUncompressedBytes = defaultNotionMaxZipUncompressedBytes
	}
	if l.MaxEntryBytes <= 0 || l.MaxEntryBytes > defaultNotionMaxZipEntryBytes {
		l.MaxEntryBytes = defaultNotionMaxZipEntryBytes
	}
	if l.MaxEntryBytes > l.MaxTotalUncompressedBytes {
		l.MaxEntryBytes = l.MaxTotalUncompressedBytes
	}
	if l.MaxEntries <= 0 || l.MaxEntries > defaultNotionMaxZipEntries {
		l.MaxEntries = defaultNotionMaxZipEntries
	}
	if l.MaxCompressionRatio <= 0 || l.MaxCompressionRatio > defaultNotionMaxZipRatio {
		l.MaxCompressionRatio = defaultNotionMaxZipRatio
	}
	if l.MinRatioCheckBytes <= 0 {
		l.MinRatioCheckBytes = defaultNotionMinRatioCheckBytes
	}
	return l
}

// NotionImportedDoc represents a cleaned Markdown document extracted from a Notion ZIP.
type NotionImportedDoc struct {
	OrigPath        string `json:"orig_path"`
	CleanPath       string `json:"clean_path"`
	Title           string `json:"title"`
	NotionID        string `json:"notion_id,omitempty"`
	ContentMarkdown string `json:"content_markdown"`
	RewrittenLinks  int    `json:"rewritten_links"`
}

// NotionImportedAsset represents a non-Markdown/non-CSV media asset extracted from a Notion ZIP.
type NotionImportedAsset struct {
	OrigPath  string `json:"orig_path"`
	CleanPath string `json:"clean_path"`
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// NotionLinkEdge records one resolved internal Markdown link between extracted files.
type NotionLinkEdge struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Label string `json:"label,omitempty"`
	Kind  string `json:"kind"` // "doc" | "asset" | "csv"
}

// NotionTableColumnSchema describes an inferred column for ext-tables import.
type NotionTableColumnSchema struct {
	Name          string   `json:"name"`
	InferredType  string   `json:"inferred_type"` // text|number|currency|percent|boolean|date|url|email|select|multi_select
	NonEmptyCount int      `json:"non_empty_count"`
	SampleValues  []string `json:"sample_values,omitempty"`
}

// NotionTableImport represents a Notion exported CSV database ready for ext-tables ingestion.
type NotionTableImport struct {
	Name         string                    `json:"name"`
	SourcePath   string                    `json:"source_path"`
	CleanPath    string                    `json:"clean_path"`
	NotionID     string                    `json:"notion_id,omitempty"`
	RowCount     int                       `json:"row_count"`
	Truncated    bool                      `json:"truncated,omitempty"`
	Columns      []NotionTableColumnSchema `json:"columns"`
	Rows         []map[string]string       `json:"rows,omitempty"`
	CompanionDir string                    `json:"companion_dir,omitempty"`
	LinkedPages  []string                  `json:"linked_pages,omitempty"`
}

// NotionImportZipStats summarizes extraction counts.
type NotionImportZipStats struct {
	TotalFiles             int   `json:"total_files"`
	DocumentsCount         int   `json:"documents_count"`
	AssetsCount            int   `json:"assets_count"`
	TablesCount            int   `json:"tables_count"`
	LinksRewritten         int   `json:"links_rewritten"`
	NestedZipsUnpacked     int   `json:"nested_zips_unpacked"`
	TotalUncompressedBytes int64 `json:"total_uncompressed_bytes"`
}

// NotionImportZipOutput is the structured result returned by notion.import_zip.
type NotionImportZipOutput struct {
	SpaceSlug    string                `json:"space_slug,omitempty"`
	Documents    []NotionImportedDoc   `json:"documents"`
	Assets       []NotionImportedAsset `json:"assets"`
	TableImports []NotionTableImport   `json:"table_imports"`
	PathMap      map[string]string     `json:"path_map"`
	Backlinks    map[string][]string   `json:"backlinks"`
	LinkEdges    []NotionLinkEdge      `json:"link_edges"`
	Stats        NotionImportZipStats  `json:"stats"`
}

type rawZipFile struct {
	origPath string
	data     []byte
}

type zipUnpackState struct {
	limits        NotionZipLimits
	totalBytes    int64
	totalEntries  int
	nestedUnpacks int
	files         []rawZipFile
	seenOrig      map[string]struct{}
}

func importNotionZipFromInput(in NotionImportZipInput) (*NotionImportZipOutput, error) {
	b64 := strings.TrimSpace(in.ZipBase64)
	if b64 == "" {
		return nil, errors.New("zip_base64 is required")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("decode zip_base64: %w", err)
		}
	}
	limits := NotionZipLimits{
		MaxTotalUncompressedBytes: in.MaxUncompressedBytes,
		MaxCompressionRatio:       in.MaxCompressionRatio,
		MaxEntries:                in.MaxEntries,
	}.normalized()

	out, err := importNotionZipBytes(raw, limits)
	if err != nil {
		return nil, err
	}
	out.SpaceSlug = strings.TrimSpace(in.SpaceSlug)
	return out, nil
}

func importNotionZipBytes(raw []byte, limits NotionZipLimits) (*NotionImportZipOutput, error) {
	limits = limits.normalized()
	if len(raw) == 0 {
		return nil, errors.New("empty zip archive")
	}
	if int64(len(raw)) > limits.MaxArchiveBytes {
		return nil, fmt.Errorf("%w: archive size %d exceeds max %d bytes", ErrNotionZipSecurity, len(raw), limits.MaxArchiveBytes)
	}

	state := &zipUnpackState{
		limits:   limits,
		seenOrig: make(map[string]struct{}),
	}
	if err := state.unpackArchive(raw, "", 0); err != nil {
		return nil, err
	}

	// Deterministic ordering by original path before collision disambiguation.
	sort.Slice(state.files, func(i, j int) bool {
		return state.files[i].origPath < state.files[j].origPath
	})

	pathMap := make(map[string]string, len(state.files))
	origLowerToOrig := make(map[string]string, len(state.files))
	notionIDByOrig := make(map[string]string, len(state.files))
	usedCleanLower := make(map[string]int, len(state.files))
	cleanKind := make(map[string]string, len(state.files))

	for _, rf := range state.files {
		cleaned, notionID := cleanNotionRelPath(rf.origPath)
		finalClean := disambiguateCleanPath(cleaned, usedCleanLower)
		pathMap[rf.origPath] = finalClean
		origLowerToOrig[strings.ToLower(rf.origPath)] = rf.origPath
		if notionID != "" {
			notionIDByOrig[rf.origPath] = notionID
		}
		ext := strings.ToLower(path.Ext(finalClean))
		switch ext {
		case ".md", ".markdown":
			cleanKind[finalClean] = "doc"
		case ".csv":
			cleanKind[finalClean] = "csv"
		default:
			cleanKind[finalClean] = "asset"
		}
	}

	out := &NotionImportZipOutput{
		Documents:    make([]NotionImportedDoc, 0),
		Assets:       make([]NotionImportedAsset, 0),
		TableImports: make([]NotionTableImport, 0),
		PathMap:      pathMap,
		Backlinks:    make(map[string][]string),
		LinkEdges:    make([]NotionLinkEdge, 0),
	}

	backlinkSet := make(map[string]map[string]struct{})
	docCleanPaths := make([]string, 0)

	for _, rf := range state.files {
		cleanPath := pathMap[rf.origPath]
		ext := strings.ToLower(path.Ext(cleanPath))
		switch ext {
		case ".md", ".markdown":
			rewritten, edges, count := rewriteNotionMarkdownLinks(
				string(rf.data),
				rf.origPath,
				cleanPath,
				pathMap,
				origLowerToOrig,
				cleanKind,
			)
			docCleanPaths = append(docCleanPaths, cleanPath)
			out.Stats.LinksRewritten += count
			for _, edge := range edges {
				out.LinkEdges = append(out.LinkEdges, edge)
				if backlinkSet[edge.To] == nil {
					backlinkSet[edge.To] = make(map[string]struct{})
				}
				backlinkSet[edge.To][edge.From] = struct{}{}
			}
			out.Documents = append(out.Documents, NotionImportedDoc{
				OrigPath:        rf.origPath,
				CleanPath:       cleanPath,
				Title:           extractImportedDocTitle(rewritten, cleanPath),
				NotionID:        notionIDByOrig[rf.origPath],
				ContentMarkdown: rewritten,
				RewrittenLinks:  count,
			})

		case ".csv":
			tbl, err := parseNotionCSVTable(rf.data, rf.origPath, cleanPath, notionIDByOrig[rf.origPath])
			if err == nil && tbl != nil {
				out.TableImports = append(out.TableImports, *tbl)
			}

		default:
			sum := sha256.Sum256(rf.data)
			mt := mime.TypeByExtension(ext)
			if mt == "" {
				mt = "application/octet-stream"
			}
			out.Assets = append(out.Assets, NotionImportedAsset{
				OrigPath:  rf.origPath,
				CleanPath: cleanPath,
				MimeType:  mt,
				SizeBytes: int64(len(rf.data)),
				SHA256:    hex.EncodeToString(sum[:]),
			})
		}
	}

	// Link companion subpage directories to each CSV database table import.
	for i := range out.TableImports {
		t := &out.TableImports[i]
		dir := path.Dir(t.CleanPath)
		stem := strings.TrimSuffix(path.Base(t.CleanPath), path.Ext(t.CleanPath))
		stemNoAll := strings.TrimSuffix(stem, "_all")
		candidateDirs := []string{joinCleanDir(dir, stem)}
		if stemNoAll != stem && stemNoAll != "" {
			candidateDirs = append(candidateDirs, joinCleanDir(dir, stemNoAll))
		}
		for _, cdir := range candidateDirs {
			prefix := cdir + "/"
			var matched []string
			for _, dp := range docCleanPaths {
				if strings.HasPrefix(dp, prefix) {
					matched = append(matched, dp)
				}
			}
			if len(matched) > 0 {
				sort.Strings(matched)
				t.CompanionDir = cdir
				t.LinkedPages = matched
				break
			}
		}
	}

	for target, sources := range backlinkSet {
		list := make([]string, 0, len(sources))
		for src := range sources {
			list = append(list, src)
		}
		sort.Strings(list)
		out.Backlinks[target] = list
	}

	out.Stats.TotalFiles = len(state.files)
	out.Stats.DocumentsCount = len(out.Documents)
	out.Stats.AssetsCount = len(out.Assets)
	out.Stats.TablesCount = len(out.TableImports)
	out.Stats.NestedZipsUnpacked = state.nestedUnpacks
	out.Stats.TotalUncompressedBytes = state.totalBytes

	return out, nil
}

func (s *zipUnpackState) unpackArchive(raw []byte, prefix string, depth int) error {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return fmt.Errorf("invalid zip archive: %w", err)
	}
	if len(zr.File) == 0 {
		return errors.New("zip archive contains no entries")
	}

	for _, f := range zr.File {
		if isZipSymlink(f) {
			return fmt.Errorf("%w: symlink entry %q is forbidden", ErrNotionZipSecurity, f.Name)
		}
		cleanEntry, isDir, err := validateNotionZipEntryName(f.Name)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrNotionZipSecurity, err)
		}
		if isDir || f.FileInfo().IsDir() {
			continue
		}
		if isMacOSJunkEntry(cleanEntry) {
			continue
		}

		s.totalEntries++
		if s.totalEntries > s.limits.MaxEntries {
			return fmt.Errorf("%w: entry count exceeds limit %d", ErrNotionZipSecurity, s.limits.MaxEntries)
		}

		if f.UncompressedSize64 > uint64(s.limits.MaxEntryBytes) {
			return fmt.Errorf("%w: entry %q declared size %d exceeds max %d", ErrNotionZipSecurity, cleanEntry, f.UncompressedSize64, s.limits.MaxEntryBytes)
		}
		remaining := s.limits.MaxTotalUncompressedBytes - s.totalBytes
		if remaining < 0 {
			return fmt.Errorf("%w: total uncompressed size exceeds max %d", ErrNotionZipSecurity, s.limits.MaxTotalUncompressedBytes)
		}
		readCap := s.limits.MaxEntryBytes
		if remaining < readCap {
			readCap = remaining
		}

		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("open zip entry %q: %w", cleanEntry, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, readCap+1))
		closeErr := rc.Close()
		if readErr != nil {
			return fmt.Errorf("read zip entry %q: %w", cleanEntry, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close zip entry %q: %w", cleanEntry, closeErr)
		}
		if int64(len(data)) > s.limits.MaxEntryBytes {
			return fmt.Errorf("%w: entry %q exceeds single-entry limit %d bytes", ErrNotionZipSecurity, cleanEntry, s.limits.MaxEntryBytes)
		}
		s.totalBytes += int64(len(data))
		if s.totalBytes > s.limits.MaxTotalUncompressedBytes {
			return fmt.Errorf("%w: total uncompressed bytes %d exceeds limit %d", ErrNotionZipSecurity, s.totalBytes, s.limits.MaxTotalUncompressedBytes)
		}
		if int64(len(data)) >= s.limits.MinRatioCheckBytes && f.Method != zip.Store {
			if f.CompressedSize64 == 0 {
				return fmt.Errorf("%w: entry %q has zero compressed size with %d uncompressed bytes", ErrNotionZipSecurity, cleanEntry, len(data))
			}
			ratio := float64(len(data)) / float64(f.CompressedSize64)
			if ratio > s.limits.MaxCompressionRatio {
				return fmt.Errorf("%w: entry %q compression ratio %.1fx exceeds limit %.1fx", ErrNotionZipSecurity, cleanEntry, ratio, s.limits.MaxCompressionRatio)
			}
		}

		fullOrig := cleanEntry
		if prefix != "" {
			fullOrig = prefix + "/" + cleanEntry
		}

		// Notion large workspace exports wrap Export-*.zip / Part-*.zip inside the outer ZIP.
		if strings.EqualFold(path.Ext(cleanEntry), ".zip") && depth < maxNotionZipNestingDepth {
			if _, zErr := zip.NewReader(bytes.NewReader(data), int64(len(data))); zErr == nil {
				s.nestedUnpacks++
				nestedPrefix := path.Dir(fullOrig)
				if nestedPrefix == "." {
					nestedPrefix = ""
				}
				if err := s.unpackArchive(data, nestedPrefix, depth+1); err != nil {
					return err
				}
				continue
			}
		}

		if _, dup := s.seenOrig[fullOrig]; dup {
			continue
		}
		s.seenOrig[fullOrig] = struct{}{}
		s.files = append(s.files, rawZipFile{origPath: fullOrig, data: data})
	}
	return nil
}

func isZipSymlink(f *zip.File) bool {
	if f.Mode()&os.ModeSymlink != 0 {
		return true
	}
	unixMode := (f.ExternalAttrs >> 16) & 0o170000
	return unixMode == 0o120000
}

func validateNotionZipEntryName(raw string) (string, bool, error) {
	if raw == "" {
		return "", false, errors.New("empty zip entry name")
	}
	if strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", false, fmt.Errorf("unsafe zip entry name %q", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", false, fmt.Errorf("absolute zip entry path %q", raw)
	}
	if len(raw) >= 2 && ((raw[0] >= 'A' && raw[0] <= 'Z') || (raw[0] >= 'a' && raw[0] <= 'z')) && raw[1] == ':' {
		return "", false, fmt.Errorf("drive-prefixed zip entry path %q", raw)
	}
	isDir := strings.HasSuffix(raw, "/")
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", false, fmt.Errorf("zip-slip path traversal in %q", raw)
		}
	}
	clean := path.Clean(raw)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false, fmt.Errorf("invalid cleaned zip entry %q", raw)
	}
	return clean, isDir, nil
}

func isMacOSJunkEntry(clean string) bool {
	if clean == "__MACOSX" || strings.HasPrefix(clean, "__MACOSX/") {
		return true
	}
	base := path.Base(clean)
	return base == ".DS_Store" || strings.HasPrefix(base, "._")
}

func cleanNotionRelPath(origPath string) (cleanPath string, notionID string) {
	parts := strings.Split(origPath, "/")
	out := make([]string, 0, len(parts))
	for i, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		isLast := i == len(parts)-1
		if !isLast {
			cleanedDir, _ := stripNotionHexSegment(seg)
			out = append(out, cleanedDir)
			continue
		}
		ext := path.Ext(seg)
		stem := strings.TrimSuffix(seg, ext)
		cleanedStem, id := stripNotionFilenameStem(stem, ext)
		if id != "" {
			notionID = id
		}
		out = append(out, cleanedStem+ext)
	}
	return strings.Join(out, "/"), notionID
}

func stripNotionHexSegment(seg string) (string, string) {
	m := reNotionHexSuffix.FindStringSubmatch(seg)
	if len(m) == 3 {
		name := strings.TrimSpace(m[1])
		if name != "" {
			return name, strings.ToLower(m[2])
		}
	}
	return seg, ""
}

func stripNotionFilenameStem(stem, ext string) (string, string) {
	if strings.EqualFold(ext, ".csv") && strings.HasSuffix(stem, "_all") {
		base := strings.TrimSuffix(stem, "_all")
		if cleaned, id := stripNotionHexSegment(base); id != "" {
			return cleaned + "_all", id
		}
	}
	return stripNotionHexSegment(stem)
}

func disambiguateCleanPath(candidate string, usedLower map[string]int) string {
	lower := strings.ToLower(candidate)
	if usedLower[lower] == 0 {
		usedLower[lower] = 1
		return candidate
	}
	dir := path.Dir(candidate)
	base := path.Base(candidate)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)

	for n := usedLower[lower] + 1; ; n++ {
		nextName := fmt.Sprintf("%s-%d%s", stem, n, ext)
		nextPath := nextName
		if dir != "." && dir != "" {
			nextPath = dir + "/" + nextName
		}
		nextLower := strings.ToLower(nextPath)
		if usedLower[nextLower] == 0 {
			usedLower[lower] = n
			usedLower[nextLower] = 1
			return nextPath
		}
	}
}

func rewriteNotionMarkdownLinks(
	md, origFrom, cleanFrom string,
	pathMap map[string]string,
	origLowerToOrig map[string]string,
	cleanKind map[string]string,
) (string, []NotionLinkEdge, int) {
	lines := strings.Split(md, "\n")
	var edges []NotionLinkEdge
	rewrittenCount := 0

	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			ch := trimmed[0]
			run := 0
			for run < len(trimmed) && trimmed[run] == ch {
				run++
			}
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = run
				continue
			} else if ch == fenceChar && run >= fenceLen && strings.TrimSpace(trimmed[run:]) == "" {
				inFence = false
				continue
			}
		}
		if inFence {
			continue
		}
		newLine, lineEdges, lineRewrites := rewriteMarkdownLineLinks(line, origFrom, cleanFrom, pathMap, origLowerToOrig, cleanKind)
		if lineRewrites > 0 {
			lines[i] = newLine
			rewrittenCount += lineRewrites
		}
		edges = append(edges, lineEdges...)
	}

	return strings.Join(lines, "\n"), edges, rewrittenCount
}

func rewriteMarkdownLineLinks(
	line, origFrom, cleanFrom string,
	pathMap map[string]string,
	origLowerToOrig map[string]string,
	cleanKind map[string]string,
) (string, []NotionLinkEdge, int) {
	if !strings.Contains(line, "](") {
		return line, nil, 0
	}
	var out strings.Builder
	out.Grow(len(line))
	var edges []NotionLinkEdge
	rewrites := 0

	n := len(line)
	i := 0
	for i < n {
		// Skip inline code spans (`...`).
		if line[i] == '`' {
			ticks := 0
			for i+ticks < n && line[i+ticks] == '`' {
				ticks++
			}
			end := strings.Index(line[i+ticks:], strings.Repeat("`", ticks))
			if end >= 0 {
				spanEnd := i + ticks + end + ticks
				out.WriteString(line[i:spanEnd])
				i = spanEnd
				continue
			}
			out.WriteByte(line[i])
			i++
			continue
		}

		// Detect [label](target) or ![alt](target).
		isImg := false
		start := i
		if line[i] == '!' && i+1 < n && line[i+1] == '[' {
			isImg = true
			i++
		}
		if line[i] == '[' {
			closeBracket := findMatchingBracket(line, i)
			if closeBracket > i && closeBracket+1 < n && line[closeBracket+1] == '(' {
				closeParen := findMatchingParen(line, closeBracket+1)
				if closeParen > closeBracket+1 {
					label := line[i+1 : closeBracket]
					rawTarget := line[closeBracket+2 : closeParen]
					newTarget, edge, changed := resolveAndRewriteTarget(
						rawTarget, label, isImg, origFrom, cleanFrom, pathMap, origLowerToOrig, cleanKind,
					)
					if isImg {
						out.WriteByte('!')
					}
					out.WriteByte('[')
					out.WriteString(label)
					out.WriteString("](")
					if changed {
						out.WriteString(newTarget)
						rewrites++
					} else {
						out.WriteString(rawTarget)
					}
					out.WriteByte(')')
					if edge != nil {
						edges = append(edges, *edge)
					}
					i = closeParen + 1
					continue
				}
			}
		}
		out.WriteString(line[start : start+1])
		i = start + 1
	}

	return out.String(), edges, rewrites
}

func findMatchingBracket(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '[' {
			depth++
		} else if s[i] == ']' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func findMatchingParen(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '(' {
			depth++
		} else if s[i] == ')' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func resolveAndRewriteTarget(
	rawTarget, label string,
	isImg bool,
	origFrom, cleanFrom string,
	pathMap map[string]string,
	origLowerToOrig map[string]string,
	cleanKind map[string]string,
) (string, *NotionLinkEdge, bool) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return rawTarget, nil, false
	}

	// Separate optional title: path "title"
	urlPart := trimmed
	titleSuffix := ""
	if strings.HasPrefix(trimmed, "<") {
		if gt := strings.IndexByte(trimmed, '>'); gt > 1 {
			urlPart = trimmed[1:gt]
			titleSuffix = trimmed[gt+1:]
		}
	} else if sp := strings.IndexAny(trimmed, " \t"); sp > 0 {
		rest := strings.TrimSpace(trimmed[sp:])
		if strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, `'`) {
			urlPart = trimmed[:sp]
			titleSuffix = trimmed[sp:]
		}
	}

	lower := strings.ToLower(urlPart)
	if strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "fdb://") {
		return rawTarget, nil, false
	}
	if strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "vbscript:") ||
		strings.HasPrefix(lower, "file:") {
		return "#unsafe-link-blocked", nil, true
	}

	fragment := ""
	if hashIdx := strings.IndexByte(urlPart, '#'); hashIdx >= 0 {
		fragment = urlPart[hashIdx:]
		urlPart = urlPart[:hashIdx]
	}
	if urlPart == "" {
		return rawTarget, nil, false
	}

	decoded, err := url.PathUnescape(urlPart)
	if err != nil {
		decoded = urlPart
	}
	decoded = strings.TrimPrefix(decoded, "./")

	origDir := path.Dir(origFrom)
	var candidateOrig string
	if origDir == "." || origDir == "" {
		candidateOrig = path.Clean(decoded)
	} else {
		candidateOrig = path.Clean(origDir + "/" + decoded)
	}
	if candidateOrig == "." || strings.HasPrefix(candidateOrig, "../") || strings.HasPrefix(candidateOrig, "/") {
		return rawTarget, nil, false
	}

	cleanTarget, ok := lookupCleanTarget(candidateOrig, pathMap, origLowerToOrig)
	if !ok {
		return rawTarget, nil, false
	}

	cleanFromDir := path.Dir(cleanFrom)
	relTarget := relPosixPath(cleanFromDir, cleanTarget)
	encodedRel := encodeMarkdownRelPath(relTarget) + fragment + titleSuffix

	kind := cleanKind[cleanTarget]
	if kind == "" {
		if isImg {
			kind = "asset"
		} else {
			kind = "doc"
		}
	}
	edge := &NotionLinkEdge{
		From:  cleanFrom,
		To:    cleanTarget,
		Label: strings.TrimSpace(label),
		Kind:  kind,
	}
	return encodedRel, edge, encodedRel != rawTarget
}

func lookupCleanTarget(candidateOrig string, pathMap map[string]string, origLowerToOrig map[string]string) (string, bool) {
	if clean, ok := pathMap[candidateOrig]; ok {
		return clean, true
	}
	if orig, ok := origLowerToOrig[strings.ToLower(candidateOrig)]; ok {
		return pathMap[orig], true
	}
	// Try adding .md if link referenced page without extension.
	if !strings.Contains(path.Base(candidateOrig), ".") {
		withMD := candidateOrig + ".md"
		if clean, ok := pathMap[withMD]; ok {
			return clean, true
		}
		if orig, ok := origLowerToOrig[strings.ToLower(withMD)]; ok {
			return pathMap[orig], true
		}
	}
	return "", false
}

func relPosixPath(fromDir, toPath string) string {
	fromDir = path.Clean(fromDir)
	toPath = path.Clean(toPath)
	if fromDir == "." || fromDir == "" {
		return toPath
	}
	fromParts := strings.Split(fromDir, "/")
	toParts := strings.Split(toPath, "/")
	common := 0
	for common < len(fromParts) && common < len(toParts)-1 && fromParts[common] == toParts[common] {
		common++
	}
	var rel []string
	for i := common; i < len(fromParts); i++ {
		rel = append(rel, "..")
	}
	rel = append(rel, toParts[common:]...)
	return strings.Join(rel, "/")
}

func encodeMarkdownRelPath(p string) string {
	// Keep readable UTF-8 CJK characters while encoding CommonMark-breaking characters.
	r := strings.NewReplacer(
		" ", "%20",
		"(", "%28",
		")", "%29",
		"<", "%3C",
		">", "%3E",
		`"`, "%22",
	)
	return r.Replace(p)
}

func extractImportedDocTitle(md, cleanPath string) string {
	for _, line := range strings.Split(md, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "# ") {
			title := strings.TrimSpace(strings.TrimPrefix(t, "# "))
			if title != "" {
				return title
			}
		}
		if t != "" && !strings.HasPrefix(t, "---") {
			break
		}
	}
	base := path.Base(cleanPath)
	return strings.TrimSuffix(base, path.Ext(base))
}

func joinCleanDir(dir, name string) string {
	if dir == "." || dir == "" {
		return name
	}
	return dir + "/" + name
}

func parseNotionCSVTable(data []byte, origPath, cleanPath, notionID string) (*NotionTableImport, error) {
	// Strip UTF-8 BOM emitted by Notion CSV exports.
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	cr := csv.NewReader(bytes.NewReader(data))
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true

	records, err := cr.ReadAll()
	if err != nil || len(records) == 0 {
		return nil, err
	}
	rawHeaders := records[0]
	if len(rawHeaders) == 0 {
		return nil, nil
	}

	headers := make([]string, len(rawHeaders))
	seenHeader := make(map[string]int, len(rawHeaders))
	for i, h := range rawHeaders {
		name := strings.TrimSpace(h)
		if name == "" {
			name = fmt.Sprintf("column_%d", i+1)
		}
		if seenHeader[name] > 0 {
			seenHeader[name]++
			name = fmt.Sprintf("%s_%d", name, seenHeader[name])
		} else {
			seenHeader[name] = 1
		}
		headers[i] = name
	}

	dataRows := records[1:]
	colSamples := make([][]string, len(headers))
	rowsOut := make([]map[string]string, 0, min(len(dataRows), maxNotionCSVInlineRows))
	truncated := len(dataRows) > maxNotionCSVInlineRows

	for ri, rec := range dataRows {
		rowMap := make(map[string]string, len(headers))
		for ci, h := range headers {
			val := ""
			if ci < len(rec) {
				val = strings.TrimSpace(rec[ci])
			}
			rowMap[h] = val
			if ri < maxNotionCSVTypeSampleRows && val != "" {
				colSamples[ci] = append(colSamples[ci], val)
			}
		}
		if ri < maxNotionCSVInlineRows {
			rowsOut = append(rowsOut, rowMap)
		}
	}

	cols := make([]NotionTableColumnSchema, len(headers))
	for ci, h := range headers {
		samples := colSamples[ci]
		previewCount := min(len(samples), 3)
		var preview []string
		if previewCount > 0 {
			preview = append([]string(nil), samples[:previewCount]...)
		}
		cols[ci] = NotionTableColumnSchema{
			Name:          h,
			InferredType:  inferNotionCSVColumnType(samples),
			NonEmptyCount: len(samples),
			SampleValues:  preview,
		}
	}

	tableName := strings.TrimSuffix(path.Base(cleanPath), path.Ext(cleanPath))
	tableName = strings.TrimSuffix(tableName, "_all")

	return &NotionTableImport{
		Name:       tableName,
		SourcePath: origPath,
		CleanPath:  cleanPath,
		NotionID:   notionID,
		RowCount:   len(dataRows),
		Truncated:  truncated,
		Columns:    cols,
		Rows:       rowsOut,
	}, nil
}

func inferNotionCSVColumnType(samples []string) string {
	if len(samples) == 0 {
		return "text"
	}

	allBool := true
	allNum := true
	allCurrency := true
	allPercent := true
	allDate := true
	allURL := true
	allEmail := true
	hasCommaList := false

	distinct := make(map[string]struct{}, len(samples))

	for _, raw := range samples {
		s := strings.TrimSpace(raw)
		distinct[s] = struct{}{}
		lower := strings.ToLower(s)

		if lower != "true" && lower != "false" && lower != "yes" && lower != "no" && lower != "checked" && lower != "unchecked" {
			allBool = false
		}
		if !isNumericString(s) {
			allNum = false
		}
		if !isCurrencyString(s) {
			allCurrency = false
		}
		if !isPercentString(s) {
			allPercent = false
		}
		if !isNotionDateString(s) {
			allDate = false
		}
		if !(strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")) {
			allURL = false
		}
		if !reEmailBasic.MatchString(s) {
			allEmail = false
		}
		if strings.Contains(s, ", ") {
			hasCommaList = true
		}
	}

	switch {
	case allBool:
		return "boolean"
	case allPercent:
		return "percent"
	case allCurrency:
		return "currency"
	case allNum:
		return "number"
	case allDate:
		return "date"
	case allURL:
		return "url"
	case allEmail:
		return "email"
	}

	if hasCommaList {
		tokenSet := make(map[string]struct{})
		totalTokens := 0
		for _, s := range samples {
			for _, tok := range strings.Split(s, ",") {
				t := strings.TrimSpace(tok)
				if t != "" {
					tokenSet[t] = struct{}{}
					totalTokens++
				}
			}
		}
		if len(tokenSet) > 0 && len(tokenSet) <= 20 && totalTokens > len(tokenSet) {
			return "multi_select"
		}
	}

	if len(samples) >= 3 && len(distinct) <= 12 && len(distinct)*2 <= len(samples) {
		return "select"
	}
	return "text"
}

func isNumericString(s string) bool {
	clean := strings.ReplaceAll(s, ",", "")
	_, err := strconv.ParseFloat(clean, 64)
	return err == nil
}

func isCurrencyString(s string) bool {
	if s == "" {
		return false
	}
	trimmed := strings.TrimSpace(s)
	hasSymbol := false
	for _, sym := range []string{"$", "¥", "￥", "€", "£", "USD ", "CNY ", "RMB "} {
		if strings.HasPrefix(trimmed, sym) {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, sym))
			hasSymbol = true
			break
		}
	}
	if !hasSymbol || trimmed == "" {
		return false
	}
	return isNumericString(trimmed)
}

func isPercentString(s string) bool {
	if !strings.HasSuffix(s, "%") {
		return false
	}
	num := strings.TrimSpace(strings.TrimSuffix(s, "%"))
	return num != "" && isNumericString(num)
}

var notionDateLayouts = []string{
	time.RFC3339,
	"2006-01-02",
	"2006/01/02",
	"2006-01-02 15:04",
	"2006-01-02 15:04:05",
	"January 2, 2006",
	"Jan 2, 2006",
	"January 2, 2006 3:04 PM",
	"Jan 2, 2006 3:04 PM",
}

func isNotionDateString(s string) bool {
	for _, layout := range notionDateLayouts {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}
