// Package main implements the pure Apache-2.0 FDBase Rich Block Document plugin (ext-doc).
//
// blocks.go implements:
//   - Flat Block Map + Base62 Fractional Indexing (100% parity with open-office-kit/go/docir)
//   - Bidirectional lossless .fdbdoc.md (GFM + CommonMark Directives + on-demand <!-- #blk_xxx -->) codec
//   - Canonical fdb.docir/v2 Document Envelope conversion and strict validation
//   - Safe fdb://<space>/vfs/file/<relPath>#block:<blkID> anchor URI constructor & parser
//   - Document outline extraction and atomic block-level patch engine
//
// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd. and FDBase Contributors.
// Licensed under the Apache License, Version 2.0.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DocIRSchemaV2         = "fdb.docir/v2"
	DocIRModalityDocument = "document"
	RootBlockID           = "root"
	MaxDocPayloadBytes    = 4 * 1024 * 1024
	MaxBlockNestingDepth  = 16
	MaxBlocksPerDocument  = 10000
	maxFdbURILength       = 2048
)

// BlockType enumerates canonical fdb.docir/v2 document block types.
type BlockType string

const (
	BlockHeading        BlockType = "heading"
	BlockParagraph      BlockType = "paragraph"
	BlockBlockquote     BlockType = "blockquote"
	BlockList           BlockType = "list"
	BlockListItem       BlockType = "list_item"
	BlockDivider        BlockType = "divider"
	BlockCallout        BlockType = "callout"
	BlockToggle         BlockType = "toggle"
	BlockColumns        BlockType = "columns"
	BlockColumn         BlockType = "column"
	BlockCode           BlockType = "code"
	BlockMathBlock      BlockType = "math_block"
	BlockDiagram        BlockType = "diagram"
	BlockImage          BlockType = "image"
	BlockFileAttachment BlockType = "file_attachment"
	BlockTable          BlockType = "table"
	BlockResourceEmbed  BlockType = "resource_embed"
	BlockOpaqueFragment BlockType = "opaque_fragment"
)

// InlineKind enumerates canonical fdb.docir/v2 inline span kinds.
type InlineKind string

const (
	InlineText        InlineKind = "text"
	InlineMath        InlineKind = "inline_math"
	InlineMention     InlineKind = "mention"
	InlineFootnoteRef InlineKind = "footnote_ref"
)

// MarkType enumerates canonical fdb.docir/v2 inline formatting marks.
type MarkType string

const (
	MarkBold       MarkType = "bold"
	MarkItalic     MarkType = "italic"
	MarkUnderline  MarkType = "underline"
	MarkStrike     MarkType = "strike"
	MarkCode       MarkType = "code"
	MarkLink       MarkType = "link"
	MarkColor      MarkType = "color"
	MarkBgColor    MarkType = "bg_color"
	MarkSup        MarkType = "sup"
	MarkSub        MarkType = "sub"
	MarkCommentRef MarkType = "comment_ref"
)

// Mark annotates an Inline run.
type Mark struct {
	Type      MarkType `json:"type"`
	Href      string   `json:"href,omitempty"`
	Token     string   `json:"token,omitempty"`
	CommentID string   `json:"comment_id,omitempty"`
}

// Inline is a single leaf inline span inside a text-bearing block.
type Inline struct {
	Kind   InlineKind `json:"kind"`
	Text   string     `json:"text,omitempty"`
	Marks  []Mark     `json:"marks,omitempty"`
	URI    string     `json:"uri,omitempty"`
	Target string     `json:"target,omitempty"`
}

// TableRow represents one row inside a table block.
type TableRow struct {
	Cells []TableCell `json:"cells"`
}

// TableCell represents one cell inside a table row.
type TableCell struct {
	Colspan  int          `json:"colspan,omitempty"`
	Rowspan  int          `json:"rowspan,omitempty"`
	Align    string       `json:"align,omitempty"`
	Inlines  []Inline     `json:"inlines,omitempty"`
	Children []DocIRBlock `json:"children,omitempty"`
}

// BlockAnchor records optional source page/coordinate provenance.
type BlockAnchor struct {
	Page          int       `json:"page,omitempty"`
	SourceBlockID string    `json:"source_block_id,omitempty"`
	BBox          []float64 `json:"bbox,omitempty"`
}

// DocBlock is a flat Block Map entry with ParentID, Base62 Fractional SortKey, and block-level Version.
type DocBlock struct {
	ID          string         `json:"id"`
	ParentID    string         `json:"parent_id"`
	SortKey     string         `json:"sort_key"`
	Type        BlockType      `json:"type"`
	Props       map[string]any `json:"props,omitempty"`
	Inlines     []Inline       `json:"inlines,omitempty"`
	Rows        []TableRow     `json:"rows,omitempty"`
	Version     int            `json:"version"`
	ExplicitID  bool           `json:"explicit_id,omitempty"`
	Anchor      *BlockAnchor   `json:"anchor,omitempty"`
	Passthrough map[string]any `json:"passthrough,omitempty"`
}

// DocDocument is the runtime flat Block Map document model managed by ext-doc.
type DocDocument struct {
	Schema         string               `json:"schema"`
	DocID          string               `json:"doc_id"`
	Title          string               `json:"title"`
	Language       string               `json:"language,omitempty"`
	Space          string               `json:"space,omitempty"`
	RelPath        string               `json:"rel_path,omitempty"`
	Version        int                  `json:"version"`
	UpdatedAt      string               `json:"updated_at,omitempty"`
	RootID         string               `json:"root_id"`
	HasFrontmatter bool                 `json:"has_frontmatter,omitempty"`
	Blocks         map[string]*DocBlock `json:"blocks"`
}

// DocIREnvelope matches open-office-kit fdb.docir/v2 Envelope for document modality.
type DocIREnvelope struct {
	Schema      string           `json:"schema"`
	Modality    string           `json:"modality"`
	DocMeta     DocMeta          `json:"doc_meta"`
	Body        *DocumentPayload `json:"body,omitempty"`
	Passthrough map[string]any   `json:"passthrough,omitempty"`
}

// DocMeta matches fdb.docir/v2 DocMeta.
type DocMeta struct {
	DocID    string      `json:"doc_id,omitempty"`
	Title    string      `json:"title"`
	Language string      `json:"language,omitempty"`
	Origin   *OriginMeta `json:"origin,omitempty"`
}

// OriginMeta records source provenance in fdb.docir/v2.
type OriginMeta struct {
	RelPath      string `json:"rel_path,omitempty"`
	MimeType     string `json:"mime_type,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	SourceSystem string `json:"source_system,omitempty"`
	Tier         string `json:"tier,omitempty"`
	Engine       string `json:"engine,omitempty"`
}

// DocumentPayload holds the hierarchical block tree in fdb.docir/v2.
type DocumentPayload struct {
	Blocks []DocIRBlock `json:"blocks"`
}

// DocIRBlock is the hierarchical block tree node in fdb.docir/v2.
type DocIRBlock struct {
	ID          string         `json:"id,omitempty"`
	ParentID    string         `json:"parent_id,omitempty"`
	SortKey     string         `json:"sort_key,omitempty"`
	Type        BlockType      `json:"type"`
	Props       map[string]any `json:"props,omitempty"`
	Inlines     []Inline       `json:"inlines,omitempty"`
	Children    []DocIRBlock   `json:"children,omitempty"`
	Rows        []TableRow     `json:"rows,omitempty"`
	Anchor      *BlockAnchor   `json:"anchor,omitempty"`
	Passthrough map[string]any `json:"passthrough,omitempty"`
}

// AnchorKind classifies the structured fragment of an fdb:// URI.
type AnchorKind string

const (
	AnchorNone   AnchorKind = ""
	AnchorBlock  AnchorKind = "block"
	AnchorSheet  AnchorKind = "sheet"
	AnchorCard   AnchorKind = "card"
	AnchorFrame  AnchorKind = "frame"
	AnchorCustom AnchorKind = "custom"
)

// FdbURI is a parsed canonical fdb:// URI.
type FdbURI struct {
	Raw          string     `json:"raw"`
	Space        string     `json:"space"`
	Provider     string     `json:"provider"`
	Kind         string     `json:"kind"`
	ResourceID   string     `json:"resource_id"`
	AnchorRaw    string     `json:"anchor_raw,omitempty"`
	AnchorKind   AnchorKind `json:"anchor_kind,omitempty"`
	AnchorTarget string     `json:"anchor_target,omitempty"`
	SheetName    string     `json:"sheet_name,omitempty"`
	SheetRange   string     `json:"sheet_range,omitempty"`
}

// OutlineItem describes a heading entry in the document Table of Contents.
type OutlineItem struct {
	BlockID   string `json:"block_id"`
	ParentID  string `json:"parent_id"`
	Level     int    `json:"level"`
	Text      string `json:"text"`
	AnchorURI string `json:"anchor_uri,omitempty"`
}

// BlockPatchOp represents one atomic operation inside doc.patch_blocks.
type BlockPatchOp struct {
	Op          string         `json:"op"`
	BlockID     string         `json:"block_id,omitempty"`
	TargetID    string         `json:"target_id,omitempty"`
	ParentID    string         `json:"parent_id,omitempty"`
	AfterID     string         `json:"after_id,omitempty"`
	BeforeID    string         `json:"before_id,omitempty"`
	Block       *DocIRBlock    `json:"block,omitempty"`
	Markdown    string         `json:"markdown,omitempty"`
	Props       map[string]any `json:"props,omitempty"`
	Title       string         `json:"title,omitempty"`
	Language    string         `json:"language,omitempty"`
	ExpectedVer int            `json:"expected_version,omitempty"`
}

// PatchBlocksRequest is the input payload for ApplyBlockPatches.
type PatchBlocksRequest struct {
	BaseVersion int            `json:"base_version,omitempty"`
	Ops         []BlockPatchOp `json:"ops"`
}

var (
	blockAnchorSuffixRe      = regexp.MustCompile(`\s+<!--\s*#([A-Za-z0-9][A-Za-z0-9_.-]{0,127})\s*-->$`)
	directiveOpenRe          = regexp.MustCompile(`^(:{3,})([a-z][a-z0-9_-]*)(?:\{([^}]*)\})?\s*$`)
	directiveCloseRe         = regexp.MustCompile(`^(:{3,})\s*$`)
	attrPairRe               = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_-]*)="([^"]*)"`)
	orderedItemRe            = regexp.MustCompile(`^\d+\.\s+(.*)$`)
	tableSepCellRe           = regexp.MustCompile(`^:?-+:?$`)
	fdbURIEncodedForbiddenRe = regexp.MustCompile(`(?i)%(?:2e|2f|5c|00|0a|0d)`)
	fdbURIDisallowedCharRe   = regexp.MustCompile(`[\\<>"';` + "`" + `?]`)
	fdbSpaceSegRe            = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	fdbBuiltinProviderRe     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	fdbExtProviderRe         = regexp.MustCompile(`^ext:(?:[a-z][a-z0-9-]{0,46}[a-z0-9]|[a-z])$`)
	fdbKindSegRe             = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	anchorIdentRe            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	sheetRangeRe             = regexp.MustCompile(`^[A-Za-z]{1,3}[1-9][0-9]*(?::[A-Za-z]{1,3}[1-9][0-9]*)?$`)

	validBlockTypes = map[BlockType]bool{
		BlockHeading:        true,
		BlockParagraph:      true,
		BlockBlockquote:     true,
		BlockList:           true,
		BlockListItem:       true,
		BlockDivider:        true,
		BlockCallout:        true,
		BlockToggle:         true,
		BlockColumns:        true,
		BlockColumn:         true,
		BlockCode:           true,
		BlockMathBlock:      true,
		BlockDiagram:        true,
		BlockImage:          true,
		BlockFileAttachment: true,
		BlockTable:          true,
		BlockResourceEmbed:  true,
		BlockOpaqueFragment: true,
	}
	validInlineKinds = map[InlineKind]bool{
		InlineText:        true,
		InlineMath:        true,
		InlineMention:     true,
		InlineFootnoteRef: true,
	}
	validMarkTypes = map[MarkType]bool{
		MarkBold:       true,
		MarkItalic:     true,
		MarkUnderline:  true,
		MarkStrike:     true,
		MarkCode:       true,
		MarkLink:       true,
		MarkColor:      true,
		MarkBgColor:    true,
		MarkSup:        true,
		MarkSub:        true,
		MarkCommentRef: true,
	}
)

// --- Base62 Fractional Indexing (100% parity with open-office-kit/go/docir/fracidx.go) ---

const fracDigits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

var fracMinIntSentinel = "A" + strings.Repeat("0", 26)

func fracDigitIndex(b byte) int {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0')
	case b >= 'A' && b <= 'Z':
		return 10 + int(b-'A')
	case b >= 'a' && b <= 'z':
		return 36 + int(b-'a')
	default:
		return -1
	}
}

func fracIntLength(head byte) (int, error) {
	if head >= 'a' && head <= 'z' {
		return int(head-'a') + 2, nil
	}
	if head >= 'A' && head <= 'Z' {
		return int('Z'-head) + 2, nil
	}
	return 0, fmt.Errorf("fracidx: invalid integer prefix %q", head)
}

// ValidateFracKey validates a canonical Base62 fractional indexing key.
func ValidateFracKey(key string) error {
	if len(key) < 2 {
		return fmt.Errorf("fracidx: key %q is too short", key)
	}
	intLen, err := fracIntLength(key[0])
	if err != nil {
		return err
	}
	if len(key) < intLen {
		return fmt.Errorf("fracidx: key %q shorter than integer prefix length %d", key, intLen)
	}
	for i := 1; i < len(key); i++ {
		if fracDigitIndex(key[i]) < 0 {
			return fmt.Errorf("fracidx: invalid Base62 digit %q at index %d", key[i], i)
		}
	}
	if key == fracMinIntSentinel {
		return errors.New("fracidx: minimum sentinel key is reserved")
	}
	frac := key[intLen:]
	if len(frac) > 0 && frac[len(frac)-1] == '0' {
		return fmt.Errorf("fracidx: key %q has non-canonical trailing '0'", key)
	}
	return nil
}

func splitFracKey(key string) (intPart, fracPart string, err error) {
	if err := ValidateFracKey(key); err != nil {
		return "", "", err
	}
	intLen, err := fracIntLength(key[0])
	if err != nil {
		return "", "", err
	}
	return key[:intLen], key[intLen:], nil
}

func incrementFracInt(intPart string) (string, bool) {
	head := intPart[0]
	digits := []byte(intPart[1:])
	carry := true
	for i := len(digits) - 1; i >= 0 && carry; i-- {
		idx := fracDigitIndex(digits[i]) + 1
		if idx == len(fracDigits) {
			digits[i] = '0'
		} else {
			digits[i] = fracDigits[idx]
			carry = false
		}
	}
	if !carry {
		return string(head) + string(digits), true
	}
	if head == 'Z' {
		return "a0", true
	}
	if head == 'z' {
		return "", false
	}
	nextHead := head + 1
	if nextHead > 'Z' {
		return string(nextHead) + strings.Repeat("0", len(digits)+1), true
	}
	return string(nextHead) + strings.Repeat("0", len(digits)-1), true
}

func decrementFracInt(intPart string) (string, bool) {
	head := intPart[0]
	digits := []byte(intPart[1:])
	borrow := true
	for i := len(digits) - 1; i >= 0 && borrow; i-- {
		idx := fracDigitIndex(digits[i]) - 1
		if idx < 0 {
			digits[i] = 'z'
		} else {
			digits[i] = fracDigits[idx]
			borrow = false
		}
	}
	if !borrow {
		res := string(head) + string(digits)
		if res == fracMinIntSentinel {
			return "", false
		}
		return res, true
	}
	if head == 'a' {
		return "Zz", true
	}
	if head == 'A' {
		return "", false
	}
	prevHead := head - 1
	if prevHead < 'a' {
		return string(prevHead) + strings.Repeat("z", len(digits)+1), true
	}
	return string(prevHead) + strings.Repeat("z", len(digits)-1), true
}

func fracMidpoint(a, b string) string {
	var prefix strings.Builder
	i := 0
	for {
		dA := 0
		if i < len(a) {
			dA = fracDigitIndex(a[i])
		}
		dB := len(fracDigits)
		if b != "" && i < len(b) {
			dB = fracDigitIndex(b[i])
		}
		if dA == dB {
			prefix.WriteByte(fracDigits[dA])
			i++
			continue
		}
		if dB-dA > 1 {
			mid := (dA + dB) / 2
			prefix.WriteByte(fracDigits[mid])
			return prefix.String()
		}
		prefix.WriteByte(fracDigits[dA])
		var tailA string
		if i+1 < len(a) {
			tailA = a[i+1:]
		}
		prefix.WriteString(fracMidpoint(tailA, ""))
		return prefix.String()
	}
}

// GenerateKeyBetween returns a canonical Base62 fractional key strictly between a and b.
func GenerateKeyBetween(a, b string) (string, error) {
	var ia, fa, ib, fb string
	var err error
	if a != "" {
		ia, fa, err = splitFracKey(a)
		if err != nil {
			return "", err
		}
	}
	if b != "" {
		ib, fb, err = splitFracKey(b)
		if err != nil {
			return "", err
		}
	}
	if a != "" && b != "" && a >= b {
		return "", fmt.Errorf("fracidx: lower bound %q must be strictly less than upper bound %q", a, b)
	}
	if a == "" && b == "" {
		return "a0", nil
	}
	if a == "" {
		if ib == fracMinIntSentinel {
			return ib + fracMidpoint("", fb), nil
		}
		if fb != "" {
			return ib, nil
		}
		if prev, ok := decrementFracInt(ib); ok {
			return prev, nil
		}
		return fracMinIntSentinel + fracMidpoint("", fb), nil
	}
	if b == "" {
		if next, ok := incrementFracInt(ia); ok {
			return next, nil
		}
		return ia + fracMidpoint(fa, ""), nil
	}
	if ia == ib {
		return ia + fracMidpoint(fa, fb), nil
	}
	if next, ok := incrementFracInt(ia); ok && next < ib {
		return next, nil
	}
	return ia + fracMidpoint(fa, ""), nil
}

// GenerateNKeysBetween returns n strictly increasing Base62 fractional keys between a and b.
func GenerateNKeysBetween(a, b string, n int) ([]string, error) {
	if n < 0 {
		return nil, fmt.Errorf("fracidx: n must be non-negative (got %d)", n)
	}
	if n == 0 {
		return []string{}, nil
	}
	if n == 1 {
		k, err := GenerateKeyBetween(a, b)
		if err != nil {
			return nil, err
		}
		return []string{k}, nil
	}
	if b == "" {
		out := make([]string, 0, n)
		cur := a
		for i := 0; i < n; i++ {
			k, err := GenerateKeyBetween(cur, "")
			if err != nil {
				return nil, err
			}
			out = append(out, k)
			cur = k
		}
		return out, nil
	}
	if a == "" {
		out := make([]string, n)
		cur := b
		for i := n - 1; i >= 0; i-- {
			k, err := GenerateKeyBetween("", cur)
			if err != nil {
				return nil, err
			}
			out[i] = k
			cur = k
		}
		return out, nil
	}
	midIdx := n / 2
	mid, err := GenerateKeyBetween(a, b)
	if err != nil {
		return nil, err
	}
	left, err := GenerateNKeysBetween(a, mid, midIdx)
	if err != nil {
		return nil, err
	}
	right, err := GenerateNKeysBetween(mid, b, n-midIdx-1)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	out = append(out, left...)
	out = append(out, mid)
	out = append(out, right...)
	return out, nil
}

// --- Safe fdb:// URI & BlockAnchorURI ---

func hasControlOrSpaceChar(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return true
		}
	}
	return false
}

// ValidateRelPath rejects absolute paths, backslashes, control chars, encoded traversal, and "."/"..".
func ValidateRelPath(relPath string) error {
	if relPath == "" {
		return errors.New("rel_path: must not be empty")
	}
	if len(relPath) > maxFdbURILength {
		return errors.New("rel_path: exceeds max length")
	}
	if strings.HasPrefix(relPath, "/") || strings.HasSuffix(relPath, "/") {
		return fmt.Errorf("rel_path: must be a normalized relative path (got %q)", relPath)
	}
	if strings.Contains(relPath, "\\") {
		return fmt.Errorf("rel_path: backslash is forbidden (got %q)", relPath)
	}
	if fdbURIEncodedForbiddenRe.MatchString(relPath) {
		return fmt.Errorf("rel_path: encoded traversal or control sequence forbidden (got %q)", relPath)
	}
	for _, r := range relPath {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return fmt.Errorf("rel_path: control character forbidden (got %q)", relPath)
		}
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("rel_path: invalid path segment %q in %q", seg, relPath)
		}
	}
	return nil
}

// ParseFdbURI strictly validates and parses an fdb:// URI and structured anchor.
func ParseFdbURI(raw string) (*FdbURI, error) {
	if raw == "" || len(raw) > maxFdbURILength {
		return nil, errors.New("uri: empty or exceeds max length")
	}
	if hasControlOrSpaceChar(raw) {
		return nil, fmt.Errorf("uri: contains control or whitespace character: %q", raw)
	}
	if fdbURIDisallowedCharRe.MatchString(raw) {
		return nil, fmt.Errorf("uri: contains disallowed character: %q", raw)
	}
	if fdbURIEncodedForbiddenRe.MatchString(raw) {
		return nil, fmt.Errorf("uri: contains forbidden percent-encoded sequence: %q", raw)
	}
	if !strings.HasPrefix(raw, "fdb://") {
		return nil, fmt.Errorf("uri: must start with fdb:// (got %q)", raw)
	}

	rest := raw[len("fdb://"):]
	var anchorRaw string
	if hashIdx := strings.IndexByte(rest, '#'); hashIdx >= 0 {
		anchorRaw = rest[hashIdx+1:]
		rest = rest[:hashIdx]
		if anchorRaw == "" || strings.ContainsRune(anchorRaw, '#') {
			return nil, fmt.Errorf("uri: malformed fragment anchor in %q", raw)
		}
	}

	parts := strings.Split(rest, "/")
	if len(parts) < 4 {
		return nil, fmt.Errorf("uri: expected fdb://<space>/<provider>/<kind>/<resource-id> (got %q)", raw)
	}
	space, provider, kind := parts[0], parts[1], parts[2]
	resParts := parts[3:]

	if !fdbSpaceSegRe.MatchString(space) {
		return nil, fmt.Errorf("uri: invalid space segment %q", space)
	}
	if strings.Contains(provider, "--") || (!fdbBuiltinProviderRe.MatchString(provider) && !fdbExtProviderRe.MatchString(provider)) {
		return nil, fmt.Errorf("uri: invalid provider segment %q", provider)
	}
	if !fdbKindSegRe.MatchString(kind) {
		return nil, fmt.Errorf("uri: invalid kind segment %q", kind)
	}

	resourceID := strings.Join(resParts, "/")
	if resourceID == "" || strings.HasPrefix(resourceID, "/") || strings.HasSuffix(resourceID, "/") {
		return nil, fmt.Errorf("uri: invalid resource_id %q", resourceID)
	}
	for _, seg := range resParts {
		if seg == "" || seg == "." || seg == ".." {
			return nil, fmt.Errorf("uri: path traversal or empty segment %q in %q", seg, raw)
		}
		if strings.ContainsRune(seg, ':') {
			for _, sub := range strings.Split(seg, ":") {
				if sub == "." || sub == ".." {
					return nil, fmt.Errorf("uri: colon-delimited traversal in segment %q", seg)
				}
			}
		}
	}

	parsed := &FdbURI{
		Raw:        raw,
		Space:      space,
		Provider:   provider,
		Kind:       kind,
		ResourceID: resourceID,
		AnchorRaw:  anchorRaw,
	}
	if anchorRaw != "" {
		if err := parseFdbAnchor(parsed, anchorRaw); err != nil {
			return nil, err
		}
	}
	return parsed, nil
}

// ValidateFdbURI returns an error if raw is not a valid canonical fdb:// URI.
func ValidateFdbURI(raw string) error {
	_, err := ParseFdbURI(raw)
	return err
}

func parseFdbAnchor(out *FdbURI, anchor string) error {
	switch {
	case strings.HasPrefix(anchor, "block:"):
		id := anchor[len("block:"):]
		if !anchorIdentRe.MatchString(id) {
			return fmt.Errorf("uri: invalid block anchor %q", anchor)
		}
		out.AnchorKind = AnchorBlock
		out.AnchorTarget = id
	case strings.HasPrefix(anchor, "card:"):
		id := anchor[len("card:"):]
		if !anchorIdentRe.MatchString(id) {
			return fmt.Errorf("uri: invalid card anchor %q", anchor)
		}
		out.AnchorKind = AnchorCard
		out.AnchorTarget = id
	case strings.HasPrefix(anchor, "frame:"):
		id := anchor[len("frame:"):]
		if !anchorIdentRe.MatchString(id) {
			return fmt.Errorf("uri: invalid frame anchor %q", anchor)
		}
		out.AnchorKind = AnchorFrame
		out.AnchorTarget = id
	case strings.HasPrefix(anchor, "sheet:"):
		body := anchor[len("sheet:"):]
		if body == "" {
			return fmt.Errorf("uri: empty sheet anchor %q", anchor)
		}
		sheetName := body
		sheetRange := ""
		if bang := strings.IndexByte(body, '!'); bang >= 0 {
			sheetName = body[:bang]
			sheetRange = body[bang+1:]
			if sheetRange == "" || !sheetRangeRe.MatchString(sheetRange) {
				return fmt.Errorf("uri: invalid sheet range %q in anchor %q", sheetRange, anchor)
			}
		}
		if sheetName == "" || strings.Contains(sheetName, "..") {
			return fmt.Errorf("uri: invalid sheet name %q in anchor %q", sheetName, anchor)
		}
		out.AnchorKind = AnchorSheet
		out.AnchorTarget = body
		out.SheetName = sheetName
		out.SheetRange = sheetRange
	default:
		out.AnchorKind = AnchorCustom
		out.AnchorTarget = anchor
	}
	return nil
}

// BlockAnchorURI builds and strictly validates a canonical mod-collab block URI:
// fdb://<space>/vfs/file/<relPath>#block:<blkID>
func BlockAnchorURI(space, relPath, blkID string) (string, error) {
	space = strings.TrimSpace(space)
	relPath = strings.TrimSpace(relPath)
	blkID = strings.TrimSpace(blkID)
	if !fdbSpaceSegRe.MatchString(space) {
		return "", fmt.Errorf("uri: invalid space %q", space)
	}
	if err := ValidateRelPath(relPath); err != nil {
		return "", err
	}
	if !anchorIdentRe.MatchString(blkID) {
		return "", fmt.Errorf("uri: invalid block id %q", blkID)
	}
	uri := fmt.Sprintf("fdb://%s/vfs/file/%s#block:%s", space, relPath, blkID)
	if err := ValidateFdbURI(uri); err != nil {
		return "", err
	}
	return uri, nil
}

// --- DocDocument Flat Block Map Operations ---

// Clone returns a deep copy of DocDocument.
func (d *DocDocument) Clone() (*DocDocument, error) {
	if d == nil {
		return nil, errors.New("document is nil")
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	var cp DocDocument
	if err := json.Unmarshal(raw, &cp); err != nil {
		return nil, err
	}
	if cp.Blocks == nil {
		cp.Blocks = make(map[string]*DocBlock)
	}
	return &cp, nil
}

// Normalize ensures consistent defaults on DocDocument and all blocks.
func (d *DocDocument) Normalize() {
	if d.Schema == "" {
		d.Schema = DocIRSchemaV2
	}
	if d.RootID == "" {
		d.RootID = RootBlockID
	}
	if d.Version <= 0 {
		d.Version = 1
	}
	if d.Blocks == nil {
		d.Blocks = make(map[string]*DocBlock)
	}
	for id, blk := range d.Blocks {
		if blk == nil {
			delete(d.Blocks, id)
			continue
		}
		if blk.ID == "" {
			blk.ID = id
		}
		if blk.ParentID == "" {
			blk.ParentID = d.RootID
		}
		if blk.Version <= 0 {
			blk.Version = 1
		}
	}
}

// ChildrenOf returns direct child blocks of parentID sorted strictly by (SortKey, ID).
func (d *DocDocument) ChildrenOf(parentID string) []*DocBlock {
	if d == nil || len(d.Blocks) == 0 {
		return nil
	}
	if parentID == "" {
		parentID = d.RootID
		if parentID == "" {
			parentID = RootBlockID
		}
	}
	out := make([]*DocBlock, 0)
	for _, blk := range d.Blocks {
		if blk != nil && blk.ParentID == parentID {
			out = append(out, blk)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SortKey != out[j].SortKey {
			return out[i].SortKey < out[j].SortKey
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// OrderedBlocks returns all blocks in depth-first reading order.
func (d *DocDocument) OrderedBlocks() []*DocBlock {
	if d == nil || len(d.Blocks) == 0 {
		return nil
	}
	rootID := d.RootID
	if rootID == "" {
		rootID = RootBlockID
	}
	out := make([]*DocBlock, 0, len(d.Blocks))
	visited := make(map[string]bool, len(d.Blocks))
	var walk func(parentID string, depth int)
	walk = func(parentID string, depth int) {
		if depth > MaxBlockNestingDepth+2 {
			return
		}
		for _, ch := range d.ChildrenOf(parentID) {
			if visited[ch.ID] {
				continue
			}
			visited[ch.ID] = true
			out = append(out, ch)
			walk(ch.ID, depth+1)
		}
	}
	walk(rootID, 0)
	return out
}

// Validate validates the entire flat Block Map and its hierarchical fdb.docir/v2 projection.
func (d *DocDocument) Validate() error {
	if d == nil {
		return errors.New("document is nil")
	}
	if d.Schema != "" && d.Schema != DocIRSchemaV2 {
		return fmt.Errorf("schema: expected %q, got %q", DocIRSchemaV2, d.Schema)
	}
	if len(d.Blocks) > MaxBlocksPerDocument {
		return fmt.Errorf("blocks: exceeds max count %d", MaxBlocksPerDocument)
	}
	if d.RelPath != "" {
		if err := ValidateRelPath(d.RelPath); err != nil {
			return err
		}
	}
	rootID := d.RootID
	if rootID == "" {
		rootID = RootBlockID
	}

	// Verify map consistency, sort keys, parent references, and cycle freedom.
	for k, blk := range d.Blocks {
		if blk == nil {
			return fmt.Errorf("blocks[%q]: nil block entry", k)
		}
		if blk.ID == "" || blk.ID != k {
			return fmt.Errorf("blocks[%q]: block id %q must match map key", k, blk.ID)
		}
		if !anchorIdentRe.MatchString(blk.ID) {
			return fmt.Errorf("blocks[%q]: invalid block id", k)
		}
		if !validBlockTypes[blk.Type] {
			return fmt.Errorf("blocks[%q]: unsupported block type %q", k, blk.Type)
		}
		if blk.SortKey != "" {
			if err := ValidateFracKey(blk.SortKey); err != nil {
				return fmt.Errorf("blocks[%q].sort_key: %w", k, err)
			}
		}
		if blk.ParentID != rootID {
			if _, ok := d.Blocks[blk.ParentID]; !ok {
				return fmt.Errorf("blocks[%q]: missing parent_id %q", k, blk.ParentID)
			}
		}
		// Cycle detection walking upward to root.
		seen := map[string]bool{blk.ID: true}
		cur := blk.ParentID
		steps := 0
		for cur != rootID {
			if seen[cur] {
				return fmt.Errorf("blocks[%q]: parent cycle detected at %q", k, cur)
			}
			seen[cur] = true
			steps++
			if steps > MaxBlockNestingDepth {
				return fmt.Errorf("blocks[%q]: maximum nesting depth (%d) exceeded", k, MaxBlockNestingDepth)
			}
			parent, ok := d.Blocks[cur]
			if !ok {
				return fmt.Errorf("blocks[%q]: missing ancestor %q", k, cur)
			}
			cur = parent.ParentID
		}
	}

	env := d.ToDocIREnvelope()
	return ValidateDocIREnvelope(env)
}

// ToTreeBlocks converts the flat Block Map into the canonical hierarchical DocIRBlock slice.
func (d *DocDocument) ToTreeBlocks() []DocIRBlock {
	if d == nil {
		return nil
	}
	rootID := d.RootID
	if rootID == "" {
		rootID = RootBlockID
	}
	return d.buildTreeChildren(rootID, 0, make(map[string]bool))
}

func (d *DocDocument) buildTreeChildren(parentID string, depth int, visited map[string]bool) []DocIRBlock {
	if depth > MaxBlockNestingDepth {
		return nil
	}
	children := d.ChildrenOf(parentID)
	if len(children) == 0 {
		return nil
	}
	out := make([]DocIRBlock, 0, len(children))
	for _, blk := range children {
		if visited[blk.ID] {
			continue
		}
		visited[blk.ID] = true
		node := DocIRBlock{
			ID:          blk.ID,
			ParentID:    blk.ParentID,
			SortKey:     blk.SortKey,
			Type:        blk.Type,
			Props:       cloneMap(blk.Props),
			Inlines:     cloneInlines(blk.Inlines),
			Rows:        cloneTableRows(blk.Rows),
			Anchor:      blk.Anchor,
			Passthrough: cloneMap(blk.Passthrough),
		}
		sub := d.buildTreeChildren(blk.ID, depth+1, visited)
		if len(sub) > 0 {
			node.Children = sub
		}
		out = append(out, node)
	}
	return out
}

// ToDocIREnvelope converts DocDocument into a canonical fdb.docir/v2 Document Envelope.
func (d *DocDocument) ToDocIREnvelope() *DocIREnvelope {
	title := d.Title
	if title == "" {
		for _, blk := range d.OrderedBlocks() {
			if blk.Type == BlockHeading {
				title = plainTextOfInlines(blk.Inlines)
				break
			}
		}
	}
	var origin *OriginMeta
	if d.RelPath != "" {
		origin = &OriginMeta{
			RelPath:      d.RelPath,
			MimeType:     "text/markdown",
			SourceSystem: "markdown",
			Tier:         "tier2_sidecar",
			Engine:       "fdbase/ext-doc",
		}
	}
	blocks := d.ToTreeBlocks()
	if blocks == nil {
		blocks = []DocIRBlock{}
	}
	return &DocIREnvelope{
		Schema:   DocIRSchemaV2,
		Modality: DocIRModalityDocument,
		DocMeta: DocMeta{
			DocID:    d.DocID,
			Title:    title,
			Language: d.Language,
			Origin:   origin,
		},
		Body: &DocumentPayload{
			Blocks: blocks,
		},
	}
}

// FromDocIREnvelope constructs a flat Block Map DocDocument from a validated fdb.docir/v2 Envelope.
func FromDocIREnvelope(env *DocIREnvelope) (*DocDocument, error) {
	if err := ValidateDocIREnvelope(env); err != nil {
		return nil, err
	}
	doc := &DocDocument{
		Schema:         DocIRSchemaV2,
		DocID:          env.DocMeta.DocID,
		Title:          env.DocMeta.Title,
		Language:       env.DocMeta.Language,
		Version:        1,
		RootID:         RootBlockID,
		HasFrontmatter: env.DocMeta.DocID != "" || env.DocMeta.Title != "" || env.DocMeta.Language != "",
		Blocks:         make(map[string]*DocBlock),
	}
	if env.DocMeta.Origin != nil {
		doc.RelPath = env.DocMeta.Origin.RelPath
	}
	seq := 0
	if env.Body != nil {
		if err := flattenTreeIntoDoc(doc, RootBlockID, env.Body.Blocks, &seq, 0); err != nil {
			return nil, err
		}
	}
	return doc, nil
}

func flattenTreeIntoDoc(doc *DocDocument, parentID string, nodes []DocIRBlock, seq *int, depth int) error {
	if depth > MaxBlockNestingDepth {
		return fmt.Errorf("blocks: maximum nesting depth (%d) exceeded", MaxBlockNestingDepth)
	}
	if len(nodes) == 0 {
		return nil
	}
	keys, err := GenerateNKeysBetween("", "", len(nodes))
	if err != nil {
		return err
	}
	for i, n := range nodes {
		*seq++
		explicitID := strings.TrimSpace(n.ID) != ""
		id := strings.TrimSpace(n.ID)
		if id == "" {
			id = fmt.Sprintf("blk_%04d", *seq)
			for _, exists := doc.Blocks[id]; exists; _, exists = doc.Blocks[id] {
				*seq++
				id = fmt.Sprintf("blk_%04d", *seq)
			}
		}
		sortKey := strings.TrimSpace(n.SortKey)
		if sortKey == "" {
			sortKey = keys[i]
		}
		blk := &DocBlock{
			ID:          id,
			ParentID:    parentID,
			SortKey:     sortKey,
			Type:        n.Type,
			Props:       cloneMap(n.Props),
			Inlines:     cloneInlines(n.Inlines),
			Rows:        cloneTableRows(n.Rows),
			Version:     1,
			ExplicitID:  explicitID,
			Anchor:      n.Anchor,
			Passthrough: cloneMap(n.Passthrough),
		}
		if _, dup := doc.Blocks[id]; dup {
			return fmt.Errorf("blocks: duplicate block id %q", id)
		}
		doc.Blocks[id] = blk
		if len(n.Children) > 0 {
			if err := flattenTreeIntoDoc(doc, id, n.Children, seq, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateDocIREnvelope validates a document fdb.docir/v2 Envelope strictly.
func ValidateDocIREnvelope(env *DocIREnvelope) error {
	if env == nil {
		return errors.New("envelope: must not be nil")
	}
	if env.Schema != DocIRSchemaV2 {
		return fmt.Errorf("schema: expected %q, got %q", DocIRSchemaV2, env.Schema)
	}
	if env.Modality != DocIRModalityDocument {
		return fmt.Errorf("modality: expected %q, got %q", DocIRModalityDocument, env.Modality)
	}
	if env.DocMeta.Origin != nil && env.DocMeta.Origin.RelPath != "" {
		if err := ValidateRelPath(env.DocMeta.Origin.RelPath); err != nil {
			return fmt.Errorf("doc_meta.origin.%w", err)
		}
	}
	if env.Body == nil {
		return errors.New("body: document modality requires body payload")
	}
	seen := make(map[string]bool)
	return validateIRBlocks(env.Body.Blocks, seen, 0)
}

func validateIRBlocks(blocks []DocIRBlock, seen map[string]bool, depth int) error {
	if depth > MaxBlockNestingDepth {
		return fmt.Errorf("blocks: maximum nesting depth (%d) exceeded", MaxBlockNestingDepth)
	}
	for i, blk := range blocks {
		if !validBlockTypes[blk.Type] {
			return fmt.Errorf("blocks[%d]: unsupported block type %q", i, blk.Type)
		}
		if blk.ID != "" {
			if seen[blk.ID] {
				return fmt.Errorf("blocks[%d]: duplicate block id %q", i, blk.ID)
			}
			seen[blk.ID] = true
		}
		if blk.SortKey != "" {
			if err := ValidateFracKey(blk.SortKey); err != nil {
				return fmt.Errorf("blocks[%d].sort_key: %w", i, err)
			}
		}
		if err := validateInlines(blk.Inlines); err != nil {
			return fmt.Errorf("blocks[%d](%s): %w", i, blk.Type, err)
		}

		switch blk.Type {
		case BlockHeading:
			lvl, ok := propInt(blk.Props, "level")
			if !ok || lvl < 1 || lvl > 6 {
				return fmt.Errorf("blocks[%d]: heading requires props.level in 1..6", i)
			}
		case BlockColumns:
			if len(blk.Children) == 0 {
				return fmt.Errorf("blocks[%d]: columns block requires at least one column child", i)
			}
			for j, ch := range blk.Children {
				if ch.Type != BlockColumn {
					return fmt.Errorf("blocks[%d].children[%d]: columns child must be type \"column\" (got %q)", i, j, ch.Type)
				}
			}
			if rawRatios, exists := blk.Props["ratios"]; exists {
				ratios, ok := toFloatSlice(rawRatios)
				if !ok || len(ratios) != len(blk.Children) {
					return fmt.Errorf("blocks[%d]: columns props.ratios length must match children count (%d)", i, len(blk.Children))
				}
				sum := 0.0
				for _, r := range ratios {
					if r <= 0 || math.IsNaN(r) || math.IsInf(r, 0) {
						return fmt.Errorf("blocks[%d]: columns ratios must be positive finite numbers", i)
					}
					sum += r
				}
				if sum <= 0 {
					return fmt.Errorf("blocks[%d]: columns ratios sum must be > 0", i)
				}
			}
		case BlockTable:
			if len(blk.Rows) == 0 {
				return fmt.Errorf("blocks[%d]: table requires at least one row", i)
			}
			for rIdx, row := range blk.Rows {
				if len(row.Cells) == 0 {
					return fmt.Errorf("blocks[%d].rows[%d]: table row requires at least one cell", i, rIdx)
				}
				for cIdx, cell := range row.Cells {
					if cell.Colspan < 0 || cell.Rowspan < 0 {
						return fmt.Errorf("blocks[%d].rows[%d].cells[%d]: colspan/rowspan must be non-negative", i, rIdx, cIdx)
					}
					if err := validateInlines(cell.Inlines); err != nil {
						return fmt.Errorf("blocks[%d].rows[%d].cells[%d]: %w", i, rIdx, cIdx, err)
					}
					if len(cell.Children) > 0 {
						if err := validateIRBlocks(cell.Children, seen, depth+1); err != nil {
							return err
						}
					}
				}
			}
		case BlockResourceEmbed:
			uri, _ := blk.Props["uri"].(string)
			if err := ValidateFdbURI(uri); err != nil {
				return fmt.Errorf("blocks[%d]: resource_embed invalid props.uri: %w", i, err)
			}
		}

		if len(blk.Children) > 0 {
			if err := validateIRBlocks(blk.Children, seen, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateInlines(inlines []Inline) error {
	for i, in := range inlines {
		if !validInlineKinds[in.Kind] {
			return fmt.Errorf("inlines[%d]: unsupported inline kind %q", i, in.Kind)
		}
		if in.URI != "" && strings.HasPrefix(in.URI, "fdb://") {
			if err := ValidateFdbURI(in.URI); err != nil {
				return fmt.Errorf("inlines[%d].uri: %w", i, err)
			}
		}
		for mIdx, mk := range in.Marks {
			if !validMarkTypes[mk.Type] {
				return fmt.Errorf("inlines[%d].marks[%d]: unsupported mark type %q", i, mIdx, mk.Type)
			}
			if mk.Type == MarkLink {
				if mk.Href == "" {
					return fmt.Errorf("inlines[%d].marks[%d]: link mark requires href", i, mIdx)
				}
				if strings.HasPrefix(mk.Href, "fdb://") {
					if err := ValidateFdbURI(mk.Href); err != nil {
						return fmt.Errorf("inlines[%d].marks[%d].href: %w", i, mIdx, err)
					}
				}
			}
		}
	}
	return nil
}

// --- Bidirectional Lossless .fdbdoc.md Codec ---

// ParseFdbDocMarkdown parses a .fdbdoc.md (or plain GFM .md) document into a validated flat Block Map DocDocument.
func ParseFdbDocMarkdown(input string) (*DocDocument, error) {
	if len(input) > MaxDocPayloadBytes {
		return nil, fmt.Errorf("markdown: input exceeds %d bytes", MaxDocPayloadBytes)
	}
	normalized := strings.ReplaceAll(input, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	meta := DocMeta{}
	hasFrontmatter := false
	idx := 0

	if len(lines) >= 2 && strings.TrimSpace(lines[0]) == "---" {
		endIdx := -1
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				endIdx = i
				break
			}
		}
		if endIdx > 0 {
			for _, fl := range lines[1:endIdx] {
				if strings.ContainsRune(fl, ':') {
					hasFrontmatter = true
					break
				}
			}
			if hasFrontmatter {
				for _, fl := range lines[1:endIdx] {
					colon := strings.IndexByte(fl, ':')
					if colon < 0 {
						continue
					}
					k := strings.TrimSpace(fl[:colon])
					v := strings.Trim(strings.TrimSpace(fl[colon+1:]), `"'`)
					switch k {
					case "fdb_schema":
						if v != DocIRSchemaV2 && v != "fdb.doc/v1" {
							return nil, fmt.Errorf("markdown: unsupported fdb_schema %q", v)
						}
					case "doc_id":
						meta.DocID = v
					case "title":
						meta.Title = v
					case "language":
						meta.Language = v
					}
				}
				idx = endIdx + 1
			}
		}
	}

	treeBlocks, err := parseMarkdownLines(lines[idx:])
	if err != nil {
		return nil, err
	}

	env := &DocIREnvelope{
		Schema:   DocIRSchemaV2,
		Modality: DocIRModalityDocument,
		DocMeta:  meta,
		Body:     &DocumentPayload{Blocks: treeBlocks},
	}
	doc, err := FromDocIREnvelope(env)
	if err != nil {
		return nil, err
	}
	doc.HasFrontmatter = hasFrontmatter
	return doc, nil
}

func parseMarkdownLines(lines []string) ([]DocIRBlock, error) {
	blocks := make([]DocIRBlock, 0)
	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			i++
			continue
		}

		// 1. CommonMark Directives (:::callout, :::columns, ::::column, :::toggle, :::embed)
		if m := directiveOpenRe.FindStringSubmatch(trimmed); m != nil {
			colons := len(m[1])
			name := m[2]
			attrs := parseDirectiveAttrs(m[3])

			closeIdx, err := findDirectiveClose(lines, i+1, colons)
			if err != nil {
				return nil, fmt.Errorf("markdown: unclosed directive :::%s at line %d", name, i+1)
			}
			blk, err := buildDirectiveBlock(name, attrs, lines[i+1:closeIdx])
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, blk)
			i = closeIdx + 1
			continue
		}

		// 2. Fenced code block
		if strings.HasPrefix(trimmed, "```") {
			lang := strings.TrimSpace(trimmed[3:])
			closeIdx := -1
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == "```" {
					closeIdx = j
					break
				}
			}
			if closeIdx < 0 {
				return nil, fmt.Errorf("markdown: unclosed fenced code block at line %d", i+1)
			}
			codeBody := strings.Join(lines[i+1:closeIdx], "\n")
			props := map[string]any{}
			if lang != "" {
				props["language"] = lang
			}
			blocks = append(blocks, DocIRBlock{
				Type:    BlockCode,
				Props:   props,
				Inlines: []Inline{{Kind: InlineText, Text: codeBody}},
			})
			i = closeIdx + 1
			continue
		}

		// 3. Divider
		if trimmed == "---" || trimmed == "***" || trimmed == "___" {
			blocks = append(blocks, DocIRBlock{Type: BlockDivider})
			i++
			continue
		}

		// 4. Heading
		if level, rest, ok := parseHeadingLine(trimmed); ok {
			content, id := stripBlockAnchor(rest)
			blocks = append(blocks, DocIRBlock{
				ID:      id,
				Type:    BlockHeading,
				Props:   map[string]any{"level": level},
				Inlines: parseInlines(content),
			})
			i++
			continue
		}

		// 5. GFM Table
		if strings.HasPrefix(trimmed, "|") && i+1 < len(lines) && isTableDelimiterLine(strings.TrimSpace(lines[i+1])) {
			tbl, nextIdx := parseTableBlock(lines, i)
			blocks = append(blocks, tbl)
			i = nextIdx
			continue
		}

		// 6. Blockquote
		if strings.HasPrefix(trimmed, ">") {
			var qLines []string
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				if !strings.HasPrefix(t, ">") {
					break
				}
				content := strings.TrimPrefix(t, ">")
				content = strings.TrimPrefix(content, " ")
				qLines = append(qLines, content)
				i++
			}
			rawText := strings.Join(qLines, "\n")
			content, id := stripBlockAnchor(rawText)
			blocks = append(blocks, DocIRBlock{
				ID:      id,
				Type:    BlockBlockquote,
				Inlines: parseInlines(content),
			})
			continue
		}

		// 7. Lists (task / unordered / ordered)
		if isListLine(trimmed) {
			listBlk, nextIdx := parseListBlock(lines, i)
			blocks = append(blocks, listBlk)
			i = nextIdx
			continue
		}

		// 8. Paragraph
		var pLines []string
		for i < len(lines) {
			t := strings.TrimSpace(lines[i])
			if t == "" ||
				directiveOpenRe.MatchString(t) ||
				strings.HasPrefix(t, "```") ||
				t == "---" || t == "***" || t == "___" ||
				strings.HasPrefix(t, ">") ||
				isListLine(t) {
				break
			}
			if _, _, ok := parseHeadingLine(t); ok {
				break
			}
			if strings.HasPrefix(t, "|") && i+1 < len(lines) && isTableDelimiterLine(strings.TrimSpace(lines[i+1])) {
				break
			}
			pLines = append(pLines, lines[i])
			i++
		}
		rawText := strings.Join(pLines, "\n")
		content, id := stripBlockAnchor(rawText)
		blocks = append(blocks, DocIRBlock{
			ID:      id,
			Type:    BlockParagraph,
			Inlines: parseInlines(content),
		})
	}
	return blocks, nil
}

func findDirectiveClose(lines []string, startIdx int, colons int) (int, error) {
	depth := 1
	inCode := false
	for j := startIdx; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if strings.HasPrefix(t, "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		if om := directiveOpenRe.FindStringSubmatch(t); om != nil && len(om[1]) == colons {
			depth++
			continue
		}
		if cm := directiveCloseRe.FindStringSubmatch(t); cm != nil && len(cm[1]) == colons {
			depth--
			if depth == 0 {
				return j, nil
			}
		}
	}
	return -1, errors.New("unclosed directive")
}

func parseDirectiveAttrs(raw string) map[string]string {
	out := make(map[string]string)
	for _, m := range attrPairRe.FindAllStringSubmatch(raw, -1) {
		out[m[1]] = m[2]
	}
	return out
}

func buildDirectiveBlock(name string, attrs map[string]string, innerLines []string) (DocIRBlock, error) {
	id := attrs["id"]
	switch name {
	case "callout":
		children, err := parseMarkdownLines(innerLines)
		if err != nil {
			return DocIRBlock{}, err
		}
		props := map[string]any{}
		if v, ok := attrs["tone"]; ok && v != "" {
			props["tone"] = v
		}
		if v, ok := attrs["icon"]; ok && v != "" {
			props["icon"] = v
		}
		return DocIRBlock{ID: id, Type: BlockCallout, Props: props, Children: children}, nil

	case "columns":
		children, err := parseMarkdownLines(innerLines)
		if err != nil {
			return DocIRBlock{}, err
		}
		props := map[string]any{}
		if rawRatios, ok := attrs["ratios"]; ok && rawRatios != "" {
			parts := strings.Split(rawRatios, ",")
			ratios := make([]float64, 0, len(parts))
			sum := 0.0
			for _, p := range parts {
				v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
				if err != nil || v <= 0 {
					return DocIRBlock{}, fmt.Errorf("markdown: invalid columns ratio %q", p)
				}
				ratios = append(ratios, v)
				sum += v
			}
			if sum > 1.5 {
				for idx := range ratios {
					ratios[idx] = math.Round((ratios[idx]/sum)*10000) / 10000
				}
			}
			props["ratios"] = ratios
		}
		return DocIRBlock{ID: id, Type: BlockColumns, Props: props, Children: children}, nil

	case "column":
		children, err := parseMarkdownLines(innerLines)
		if err != nil {
			return DocIRBlock{}, err
		}
		return DocIRBlock{ID: id, Type: BlockColumn, Children: children}, nil

	case "toggle":
		children, err := parseMarkdownLines(innerLines)
		if err != nil {
			return DocIRBlock{}, err
		}
		props := map[string]any{}
		if v, ok := attrs["summary"]; ok {
			props["summary"] = v
		}
		if v, ok := attrs["open"]; ok {
			props["open"] = (v == "true")
		}
		return DocIRBlock{ID: id, Type: BlockToggle, Props: props, Children: children}, nil

	case "embed":
		uri := attrs["uri"]
		if err := ValidateFdbURI(uri); err != nil {
			return DocIRBlock{}, fmt.Errorf("markdown: embed invalid uri: %w", err)
		}
		props := map[string]any{"uri": uri}
		if h, ok := attrs["height"]; ok && h != "" {
			if n, err := strconv.Atoi(h); err == nil && n > 0 {
				props["height"] = n
			}
		}
		var summaryLines []string
		for _, ln := range innerLines {
			t := strings.TrimSpace(ln)
			if t == "" || strings.HasPrefix(t, "<!--") {
				continue
			}
			if strings.HasPrefix(t, ">") {
				t = strings.TrimSpace(strings.TrimPrefix(t, ">"))
			}
			summaryLines = append(summaryLines, t)
		}
		if len(summaryLines) > 0 {
			props["fallback_summary"] = strings.Join(summaryLines, "\n")
		}
		return DocIRBlock{ID: id, Type: BlockResourceEmbed, Props: props}, nil

	default:
		return DocIRBlock{}, fmt.Errorf("markdown: unsupported directive :::%s", name)
	}
}

func parseHeadingLine(trimmed string) (int, string, bool) {
	lvl := 0
	for lvl < len(trimmed) && trimmed[lvl] == '#' {
		lvl++
	}
	if lvl < 1 || lvl > 6 || lvl >= len(trimmed) || trimmed[lvl] != ' ' {
		return 0, "", false
	}
	return lvl, strings.TrimSpace(trimmed[lvl+1:]), true
}

func stripBlockAnchor(text string) (string, string) {
	m := blockAnchorSuffixRe.FindStringSubmatchIndex(text)
	if m == nil {
		return text, ""
	}
	return text[:m[0]], text[m[2]:m[3]]
}

func splitTableCells(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	parts := strings.Split(s, "|")
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.TrimSpace(p)
	}
	return out
}

func isTableDelimiterLine(line string) bool {
	if !strings.HasPrefix(line, "|") {
		return false
	}
	cells := splitTableCells(line)
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		if !tableSepCellRe.MatchString(c) {
			return false
		}
	}
	return true
}

func parseTableBlock(lines []string, start int) (DocIRBlock, int) {
	headerCells := splitTableCells(lines[start])
	sepCells := splitTableCells(lines[start+1])
	aligns := make([]string, len(headerCells))
	for i := range headerCells {
		if i < len(sepCells) {
			c := sepCells[i]
			switch {
			case strings.HasPrefix(c, ":") && strings.HasSuffix(c, ":"):
				aligns[i] = "center"
			case strings.HasSuffix(c, ":"):
				aligns[i] = "right"
			case strings.HasPrefix(c, ":"):
				aligns[i] = "left"
			}
		}
	}

	makeRow := func(vals []string) TableRow {
		cells := make([]TableCell, len(vals))
		for i, v := range vals {
			align := ""
			if i < len(aligns) {
				align = aligns[i]
			}
			cells[i] = TableCell{
				Colspan: 1,
				Rowspan: 1,
				Align:   align,
				Inlines: parseInlines(v),
			}
		}
		return TableRow{Cells: cells}
	}

	rows := []TableRow{makeRow(headerCells)}
	i := start + 2
	for i < len(lines) {
		t := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(t, "|") {
			break
		}
		rows = append(rows, makeRow(splitTableCells(t)))
		i++
	}
	return DocIRBlock{
		Type:  BlockTable,
		Props: map[string]any{"header_rows": 1},
		Rows:  rows,
	}, i
}

func isListLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") || orderedItemRe.MatchString(trimmed)
}

func parseListBlock(lines []string, start int) (DocIRBlock, int) {
	first := strings.TrimSpace(lines[start])
	ordered := orderedItemRe.MatchString(first)
	isTask := strings.HasPrefix(first, "- [x] ") || strings.HasPrefix(first, "- [X] ") || strings.HasPrefix(first, "- [ ] ")

	items := make([]DocIRBlock, 0)
	i := start
	for i < len(lines) {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			break
		}
		if ordered {
			m := orderedItemRe.FindStringSubmatch(t)
			if m == nil {
				break
			}
			content, id := stripBlockAnchor(m[1])
			items = append(items, DocIRBlock{ID: id, Type: BlockListItem, Inlines: parseInlines(content)})
			i++
			continue
		}
		if strings.HasPrefix(t, "- [x] ") || strings.HasPrefix(t, "- [X] ") {
			isTask = true
			content, id := stripBlockAnchor(t[6:])
			items = append(items, DocIRBlock{
				ID:      id,
				Type:    BlockListItem,
				Props:   map[string]any{"checked": true},
				Inlines: parseInlines(content),
			})
			i++
			continue
		}
		if strings.HasPrefix(t, "- [ ] ") {
			isTask = true
			content, id := stripBlockAnchor(t[6:])
			items = append(items, DocIRBlock{
				ID:      id,
				Type:    BlockListItem,
				Props:   map[string]any{"checked": false},
				Inlines: parseInlines(content),
			})
			i++
			continue
		}
		if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
			content, id := stripBlockAnchor(t[2:])
			items = append(items, DocIRBlock{ID: id, Type: BlockListItem, Inlines: parseInlines(content)})
			i++
			continue
		}
		break
	}

	props := map[string]any{"ordered": ordered}
	if isTask {
		props["task"] = true
	}
	return DocIRBlock{Type: BlockList, Props: props, Children: items}, i
}

func parseInlines(s string) []Inline {
	out := make([]Inline, 0)
	var plain strings.Builder
	flushPlain := func() {
		if plain.Len() > 0 {
			out = append(out, Inline{Kind: InlineText, Text: plain.String()})
			plain.Reset()
		}
	}

	i := 0
	for i < len(s) {
		if s[i] == '`' {
			if end := strings.IndexByte(s[i+1:], '`'); end >= 0 {
				flushPlain()
				out = append(out, Inline{
					Kind:  InlineText,
					Text:  s[i+1 : i+1+end],
					Marks: []Mark{{Type: MarkCode}},
				})
				i = i + 1 + end + 1
				continue
			}
		}
		if i+1 < len(s) && s[i] == '*' && s[i+1] == '*' {
			if end := strings.Index(s[i+2:], "**"); end >= 0 {
				flushPlain()
				out = append(out, Inline{
					Kind:  InlineText,
					Text:  s[i+2 : i+2+end],
					Marks: []Mark{{Type: MarkBold}},
				})
				i = i + 2 + end + 2
				continue
			}
		}
		if i+1 < len(s) && s[i] == '~' && s[i+1] == '~' {
			if end := strings.Index(s[i+2:], "~~"); end >= 0 {
				flushPlain()
				out = append(out, Inline{
					Kind:  InlineText,
					Text:  s[i+2 : i+2+end],
					Marks: []Mark{{Type: MarkStrike}},
				})
				i = i + 2 + end + 2
				continue
			}
		}
		if s[i] == '*' {
			if end := strings.IndexByte(s[i+1:], '*'); end > 0 {
				flushPlain()
				out = append(out, Inline{
					Kind:  InlineText,
					Text:  s[i+1 : i+1+end],
					Marks: []Mark{{Type: MarkItalic}},
				})
				i = i + 1 + end + 1
				continue
			}
		}
		if s[i] == '[' {
			if closeBracket := strings.IndexByte(s[i+1:], ']'); closeBracket >= 0 {
				afterBracket := i + 1 + closeBracket + 1
				if afterBracket < len(s) && s[afterBracket] == '(' {
					if closeParen := strings.IndexByte(s[afterBracket+1:], ')'); closeParen >= 0 {
						label := s[i+1 : i+1+closeBracket]
						href := s[afterBracket+1 : afterBracket+1+closeParen]
						flushPlain()
						out = append(out, Inline{
							Kind:  InlineText,
							Text:  label,
							Marks: []Mark{{Type: MarkLink, Href: href}},
						})
						i = afterBracket + 1 + closeParen + 1
						continue
					}
				}
			}
		}
		plain.WriteByte(s[i])
		i++
	}
	flushPlain()
	return out
}

// SerializeFdbDocMarkdown deterministically serializes DocDocument back to .fdbdoc.md.
// Only blocks with ExplicitID == true emit <!-- #blk_xxx --> / id="blk_xxx" anchors,
// keeping plain GFM prose completely clean.
func SerializeFdbDocMarkdown(doc *DocDocument) (string, error) {
	return serializeDocMarkdown(doc, false)
}

// SerializeFdbDocMarkdownWithAllIDs serializes DocDocument with explicit IDs on every block
// so AI Agents can read low-token Markdown with exact block_id anchors.
func SerializeFdbDocMarkdownWithAllIDs(doc *DocDocument) (string, error) {
	return serializeDocMarkdown(doc, true)
}

func serializeDocMarkdown(doc *DocDocument, emitAllIDs bool) (string, error) {
	if doc == nil {
		return "", errors.New("document is nil")
	}
	if err := doc.Validate(); err != nil {
		return "", err
	}

	var parts []string
	if doc.HasFrontmatter || doc.DocID != "" || doc.Title != "" || doc.Language != "" {
		if doc.HasFrontmatter || emitAllIDs || doc.DocID != "" || doc.Title != "" || doc.Language != "" {
			var fm []string
			fm = append(fm, "---")
			fm = append(fm, "fdb_schema: "+DocIRSchemaV2)
			if doc.DocID != "" {
				fm = append(fm, "doc_id: "+doc.DocID)
			}
			if doc.Title != "" {
				fm = append(fm, "title: "+doc.Title)
			}
			if doc.Language != "" {
				fm = append(fm, "language: "+doc.Language)
			}
			fm = append(fm, "---")
			parts = append(parts, strings.Join(fm, "\n"))
		}
	}

	rootID := doc.RootID
	if rootID == "" {
		rootID = RootBlockID
	}
	bodyStr, err := serializeFlatChildren(doc, rootID, emitAllIDs, 0)
	if err != nil {
		return "", err
	}
	if bodyStr != "" {
		parts = append(parts, bodyStr)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return strings.Join(parts, "\n\n") + "\n", nil
}

func serializeFlatChildren(doc *DocDocument, parentID string, emitAllIDs bool, depth int) (string, error) {
	if depth > MaxBlockNestingDepth {
		return "", fmt.Errorf("markdown: maximum nesting depth (%d) exceeded", MaxBlockNestingDepth)
	}
	children := doc.ChildrenOf(parentID)
	rendered := make([]string, 0, len(children))
	for _, blk := range children {
		s, err := serializeFlatBlock(doc, blk, emitAllIDs, depth)
		if err != nil {
			return "", err
		}
		rendered = append(rendered, s)
	}
	return strings.Join(rendered, "\n\n"), nil
}

func emittedIDFor(blk *DocBlock, emitAllIDs bool) string {
	if blk == nil {
		return ""
	}
	if emitAllIDs || blk.ExplicitID {
		return blk.ID
	}
	return ""
}

func formatAnchorSuffix(id string) string {
	if id == "" {
		return ""
	}
	return " <!-- #" + id + " -->"
}

func serializeFlatBlock(doc *DocDocument, blk *DocBlock, emitAllIDs bool, depth int) (string, error) {
	id := emittedIDFor(blk, emitAllIDs)
	switch blk.Type {
	case BlockHeading:
		lvl, _ := propInt(blk.Props, "level")
		if lvl < 1 || lvl > 6 {
			lvl = 1
		}
		return strings.Repeat("#", lvl) + " " + serializeInlines(blk.Inlines) + formatAnchorSuffix(id), nil

	case BlockParagraph:
		return serializeInlines(blk.Inlines) + formatAnchorSuffix(id), nil

	case BlockBlockquote:
		text := serializeInlines(blk.Inlines) + formatAnchorSuffix(id)
		lines := strings.Split(text, "\n")
		for idx, ln := range lines {
			lines[idx] = "> " + ln
		}
		return strings.Join(lines, "\n"), nil

	case BlockDivider:
		return "---", nil

	case BlockCode:
		lang, _ := blk.Props["language"].(string)
		code := serializeInlines(blk.Inlines)
		return "```" + lang + "\n" + code + "\n```", nil

	case BlockList:
		ordered, _ := blk.Props["ordered"].(bool)
		items := doc.ChildrenOf(blk.ID)
		lines := make([]string, 0, len(items))
		for idx, item := range items {
			text := serializeInlines(item.Inlines) + formatAnchorSuffix(emittedIDFor(item, emitAllIDs))
			if ordered {
				lines = append(lines, fmt.Sprintf("%d. %s", idx+1, text))
			} else if checked, hasCheck := item.Props["checked"].(bool); hasCheck {
				mark := " "
				if checked {
					mark = "x"
				}
				lines = append(lines, fmt.Sprintf("- [%s] %s", mark, text))
			} else {
				lines = append(lines, "- "+text)
			}
		}
		return strings.Join(lines, "\n"), nil

	case BlockTable:
		if len(blk.Rows) == 0 {
			return "", nil
		}
		var lines []string
		formatRow := func(r TableRow) string {
			cells := make([]string, len(r.Cells))
			for i, c := range r.Cells {
				cells[i] = serializeInlines(c.Inlines)
			}
			return "| " + strings.Join(cells, " | ") + " |"
		}
		lines = append(lines, formatRow(blk.Rows[0]))
		seps := make([]string, len(blk.Rows[0].Cells))
		for i, c := range blk.Rows[0].Cells {
			switch c.Align {
			case "left":
				seps[i] = ":---"
			case "center":
				seps[i] = ":---:"
			case "right":
				seps[i] = "---:"
			default:
				seps[i] = "---"
			}
		}
		lines = append(lines, "| "+strings.Join(seps, " | ")+" |")
		for _, r := range blk.Rows[1:] {
			lines = append(lines, formatRow(r))
		}
		return strings.Join(lines, "\n"), nil

	case BlockCallout:
		var attrs []string
		if tone, _ := blk.Props["tone"].(string); tone != "" {
			attrs = append(attrs, fmt.Sprintf(`tone="%s"`, tone))
		}
		if icon, _ := blk.Props["icon"].(string); icon != "" {
			attrs = append(attrs, fmt.Sprintf(`icon="%s"`, icon))
		}
		if id != "" {
			attrs = append(attrs, fmt.Sprintf(`id="%s"`, id))
		}
		inner, err := serializeFlatChildren(doc, blk.ID, emitAllIDs, depth+1)
		if err != nil {
			return "", err
		}
		header := ":::callout"
		if len(attrs) > 0 {
			header += "{" + strings.Join(attrs, " ") + "}"
		}
		return header + "\n" + inner + "\n:::", nil

	case BlockColumns:
		var attrs []string
		if rawRatios, exists := blk.Props["ratios"]; exists {
			if ratios, ok := toFloatSlice(rawRatios); ok && len(ratios) > 0 {
				parts := make([]string, len(ratios))
				for i, r := range ratios {
					pct := r * 100
					if math.Abs(pct-math.Round(pct)) < 1e-6 {
						parts[i] = strconv.Itoa(int(math.Round(pct)))
					} else {
						parts[i] = strconv.FormatFloat(r, 'f', -1, 64)
					}
				}
				attrs = append(attrs, fmt.Sprintf(`ratios="%s"`, strings.Join(parts, ",")))
			}
		}
		if id != "" {
			attrs = append(attrs, fmt.Sprintf(`id="%s"`, id))
		}
		cols := doc.ChildrenOf(blk.ID)
		colParts := make([]string, 0, len(cols))
		for _, col := range cols {
			inner, err := serializeFlatChildren(doc, col.ID, emitAllIDs, depth+1)
			if err != nil {
				return "", err
			}
			colParts = append(colParts, "::::column\n"+inner+"\n::::")
		}
		header := ":::columns"
		if len(attrs) > 0 {
			header += "{" + strings.Join(attrs, " ") + "}"
		}
		return header + "\n" + strings.Join(colParts, "\n") + "\n:::", nil

	case BlockToggle:
		var attrs []string
		if summary, _ := blk.Props["summary"].(string); summary != "" {
			attrs = append(attrs, fmt.Sprintf(`summary="%s"`, summary))
		}
		if open, ok := blk.Props["open"].(bool); ok {
			attrs = append(attrs, fmt.Sprintf(`open="%t"`, open))
		}
		if id != "" {
			attrs = append(attrs, fmt.Sprintf(`id="%s"`, id))
		}
		inner, err := serializeFlatChildren(doc, blk.ID, emitAllIDs, depth+1)
		if err != nil {
			return "", err
		}
		header := ":::toggle"
		if len(attrs) > 0 {
			header += "{" + strings.Join(attrs, " ") + "}"
		}
		return header + "\n" + inner + "\n:::", nil

	case BlockResourceEmbed:
		var attrs []string
		if uri, _ := blk.Props["uri"].(string); uri != "" {
			attrs = append(attrs, fmt.Sprintf(`uri="%s"`, uri))
		}
		if h, ok := propInt(blk.Props, "height"); ok && h > 0 {
			attrs = append(attrs, fmt.Sprintf(`height="%d"`, h))
		}
		if id != "" {
			attrs = append(attrs, fmt.Sprintf(`id="%s"`, id))
		}
		body := ""
		if summary, _ := blk.Props["fallback_summary"].(string); summary != "" {
			sLines := strings.Split(summary, "\n")
			for i, ln := range sLines {
				sLines[i] = "> " + ln
			}
			body = strings.Join(sLines, "\n")
		}
		if body == "" {
			return fmt.Sprintf(":::embed{%s}\n:::", strings.Join(attrs, " ")), nil
		}
		return fmt.Sprintf(":::embed{%s}\n%s\n:::", strings.Join(attrs, " "), body), nil

	default:
		return "", fmt.Errorf("markdown: unsupported block type %q for serialization", blk.Type)
	}
}

func serializeInlines(inlines []Inline) string {
	var b strings.Builder
	for _, in := range inlines {
		text := in.Text
		for _, mk := range in.Marks {
			switch mk.Type {
			case MarkCode:
				text = "`" + text + "`"
			case MarkBold:
				text = "**" + text + "**"
			case MarkItalic:
				text = "*" + text + "*"
			case MarkStrike:
				text = "~~" + text + "~~"
			case MarkLink:
				text = "[" + text + "](" + mk.Href + ")"
			}
		}
		b.WriteString(text)
	}
	return b.String()
}

func plainTextOfInlines(inlines []Inline) string {
	var b strings.Builder
	for _, in := range inlines {
		b.WriteString(in.Text)
	}
	return strings.TrimSpace(b.String())
}

// ExtractOutline extracts all heading blocks in reading order with optional canonical anchor URIs.
func ExtractOutline(doc *DocDocument) []OutlineItem {
	if doc == nil {
		return []OutlineItem{}
	}
	out := make([]OutlineItem, 0)
	for _, blk := range doc.OrderedBlocks() {
		if blk.Type != BlockHeading {
			continue
		}
		lvl, ok := propInt(blk.Props, "level")
		if !ok || lvl < 1 || lvl > 6 {
			lvl = 1
		}
		item := OutlineItem{
			BlockID:  blk.ID,
			ParentID: blk.ParentID,
			Level:    lvl,
			Text:     plainTextOfInlines(blk.Inlines),
		}
		if doc.Space != "" && doc.RelPath != "" {
			if uri, err := BlockAnchorURI(doc.Space, doc.RelPath, blk.ID); err == nil {
				item.AnchorURI = uri
			}
		}
		out = append(out, item)
	}
	return out
}

// --- Atomic Block Patching ---

// ApplyBlockPatches applies a sequence of atomic block patch ops onto a cloned DocDocument.
func ApplyBlockPatches(doc *DocDocument, req PatchBlocksRequest) (*DocDocument, error) {
	if doc == nil {
		return nil, errors.New("document is required")
	}
	if len(req.Ops) == 0 {
		return nil, errors.New("ops must not be empty")
	}
	cp, err := doc.Clone()
	if err != nil {
		return nil, err
	}
	cp.Normalize()

	if req.BaseVersion > 0 && cp.Version != req.BaseVersion {
		return nil, fmt.Errorf("version_conflict: expected base_version %d, current version is %d", req.BaseVersion, cp.Version)
	}

	nextIDCounter := len(cp.Blocks) + 1
	genBlockID := func(preferred string) string {
		if preferred != "" && anchorIdentRe.MatchString(preferred) {
			if _, exists := cp.Blocks[preferred]; !exists {
				return preferred
			}
		}
		for {
			cand := fmt.Sprintf("blk_%04d", nextIDCounter)
			nextIDCounter++
			if _, exists := cp.Blocks[cand]; !exists {
				return cand
			}
		}
	}

	for opIdx, op := range req.Ops {
		switch strings.ToLower(strings.TrimSpace(op.Op)) {
		case "set_meta":
			if op.Title != "" {
				cp.Title = op.Title
				cp.HasFrontmatter = true
			}
			if op.Language != "" {
				cp.Language = op.Language
				cp.HasFrontmatter = true
			}

		case "replace_block":
			targetID := firstNonEmpty(op.BlockID, op.TargetID)
			existing, ok := cp.Blocks[targetID]
			if !ok {
				return nil, fmt.Errorf("ops[%d]: block %q not found", opIdx, targetID)
			}
			if op.ExpectedVer > 0 && existing.Version != op.ExpectedVer {
				return nil, fmt.Errorf("ops[%d]: block %q version conflict (expected %d, current %d)", opIdx, targetID, op.ExpectedVer, existing.Version)
			}
			repl, err := resolvePatchBlockInput(op.Block, op.Markdown)
			if err != nil {
				return nil, fmt.Errorf("ops[%d]: %w", opIdx, err)
			}
			// Remove old children if replacement provides new children or changes block type.
			if len(repl.Children) > 0 || repl.Type != existing.Type {
				deleteSubtreeChildren(cp, existing.ID)
			}
			existing.Type = repl.Type
			existing.Props = cloneMap(repl.Props)
			existing.Inlines = cloneInlines(repl.Inlines)
			existing.Rows = cloneTableRows(repl.Rows)
			existing.Version++
			if len(repl.Children) > 0 {
				if err := insertTreeChildren(cp, existing.ID, repl.Children, genBlockID); err != nil {
					return nil, fmt.Errorf("ops[%d]: %w", opIdx, err)
				}
			}

		case "update_props":
			targetID := firstNonEmpty(op.BlockID, op.TargetID)
			existing, ok := cp.Blocks[targetID]
			if !ok {
				return nil, fmt.Errorf("ops[%d]: block %q not found", opIdx, targetID)
			}
			if op.ExpectedVer > 0 && existing.Version != op.ExpectedVer {
				return nil, fmt.Errorf("ops[%d]: block %q version conflict (expected %d, current %d)", opIdx, targetID, op.ExpectedVer, existing.Version)
			}
			if existing.Props == nil {
				existing.Props = make(map[string]any)
			}
			for k, v := range op.Props {
				if v == nil {
					delete(existing.Props, k)
				} else {
					existing.Props[k] = v
				}
			}
			existing.Version++

		case "insert_after", "insert_before", "insert_child":
			node, err := resolvePatchBlockInput(op.Block, op.Markdown)
			if err != nil {
				return nil, fmt.Errorf("ops[%d]: %w", opIdx, err)
			}
			var parentID, lowerKey, upperKey string
			switch strings.ToLower(strings.TrimSpace(op.Op)) {
			case "insert_after":
				refID := firstNonEmpty(op.AfterID, op.TargetID)
				if refID == "" {
					parentID = firstNonEmpty(op.ParentID, cp.RootID)
					sibs := cp.ChildrenOf(parentID)
					if len(sibs) > 0 {
						lowerKey = sibs[len(sibs)-1].SortKey
					}
				} else {
					ref, ok := cp.Blocks[refID]
					if !ok {
						return nil, fmt.Errorf("ops[%d]: after_id %q not found", opIdx, refID)
					}
					parentID = ref.ParentID
					sibs := cp.ChildrenOf(parentID)
					for idx, s := range sibs {
						if s.ID == refID {
							lowerKey = s.SortKey
							if idx+1 < len(sibs) {
								upperKey = sibs[idx+1].SortKey
							}
							break
						}
					}
				}
			case "insert_before":
				refID := firstNonEmpty(op.BeforeID, op.TargetID)
				if refID == "" {
					parentID = firstNonEmpty(op.ParentID, cp.RootID)
					sibs := cp.ChildrenOf(parentID)
					if len(sibs) > 0 {
						upperKey = sibs[0].SortKey
					}
				} else {
					ref, ok := cp.Blocks[refID]
					if !ok {
						return nil, fmt.Errorf("ops[%d]: before_id %q not found", opIdx, refID)
					}
					parentID = ref.ParentID
					sibs := cp.ChildrenOf(parentID)
					for idx, s := range sibs {
						if s.ID == refID {
							upperKey = s.SortKey
							if idx > 0 {
								lowerKey = sibs[idx-1].SortKey
							}
							break
						}
					}
				}
			case "insert_child":
				parentID = firstNonEmpty(op.ParentID, op.TargetID, cp.RootID)
				if parentID != cp.RootID {
					if _, ok := cp.Blocks[parentID]; !ok {
						return nil, fmt.Errorf("ops[%d]: parent_id %q not found", opIdx, parentID)
					}
				}
				sibs := cp.ChildrenOf(parentID)
				if len(sibs) > 0 {
					lowerKey = sibs[len(sibs)-1].SortKey
				}
			}

			sortKey, err := GenerateKeyBetween(lowerKey, upperKey)
			if err != nil {
				return nil, fmt.Errorf("ops[%d]: sort key generation failed: %w", opIdx, err)
			}
			explicitID := strings.TrimSpace(op.BlockID) != "" || strings.TrimSpace(node.ID) != ""
			newID := genBlockID(firstNonEmpty(op.BlockID, node.ID))
			cp.Blocks[newID] = &DocBlock{
				ID:         newID,
				ParentID:   parentID,
				SortKey:    sortKey,
				Type:       node.Type,
				Props:      cloneMap(node.Props),
				Inlines:    cloneInlines(node.Inlines),
				Rows:       cloneTableRows(node.Rows),
				Version:    1,
				ExplicitID: explicitID,
			}
			if len(node.Children) > 0 {
				if err := insertTreeChildren(cp, newID, node.Children, genBlockID); err != nil {
					return nil, fmt.Errorf("ops[%d]: %w", opIdx, err)
				}
			}

		case "move_block":
			blkID := firstNonEmpty(op.BlockID, op.TargetID)
			blk, ok := cp.Blocks[blkID]
			if !ok {
				return nil, fmt.Errorf("ops[%d]: block %q not found", opIdx, blkID)
			}
			newParent := firstNonEmpty(op.ParentID, blk.ParentID)
			if newParent != cp.RootID {
				if _, ok := cp.Blocks[newParent]; !ok {
					return nil, fmt.Errorf("ops[%d]: parent_id %q not found", opIdx, newParent)
				}
				if isDescendantOf(cp, newParent, blkID) || newParent == blkID {
					return nil, fmt.Errorf("ops[%d]: cannot move block %q into its own descendant %q", opIdx, blkID, newParent)
				}
			}
			sibs := make([]*DocBlock, 0)
			for _, s := range cp.ChildrenOf(newParent) {
				if s.ID != blkID {
					sibs = append(sibs, s)
				}
			}
			var lowerKey, upperKey string
			switch {
			case op.AfterID != "":
				found := false
				for idx, s := range sibs {
					if s.ID == op.AfterID {
						lowerKey = s.SortKey
						if idx+1 < len(sibs) {
							upperKey = sibs[idx+1].SortKey
						}
						found = true
						break
					}
				}
				if !found {
					return nil, fmt.Errorf("ops[%d]: after_id %q not found under parent %q", opIdx, op.AfterID, newParent)
				}
			case op.BeforeID != "":
				found := false
				for idx, s := range sibs {
					if s.ID == op.BeforeID {
						upperKey = s.SortKey
						if idx > 0 {
							lowerKey = sibs[idx-1].SortKey
						}
						found = true
						break
					}
				}
				if !found {
					return nil, fmt.Errorf("ops[%d]: before_id %q not found under parent %q", opIdx, op.BeforeID, newParent)
				}
			default:
				if len(sibs) > 0 {
					lowerKey = sibs[len(sibs)-1].SortKey
				}
			}
			newKey, err := GenerateKeyBetween(lowerKey, upperKey)
			if err != nil {
				return nil, fmt.Errorf("ops[%d]: %w", opIdx, err)
			}
			blk.ParentID = newParent
			blk.SortKey = newKey
			blk.Version++

		case "delete_block":
			blkID := firstNonEmpty(op.BlockID, op.TargetID)
			if _, ok := cp.Blocks[blkID]; !ok {
				return nil, fmt.Errorf("ops[%d]: block %q not found", opIdx, blkID)
			}
			deleteSubtreeChildren(cp, blkID)
			delete(cp.Blocks, blkID)

		default:
			return nil, fmt.Errorf("ops[%d]: unsupported op %q", opIdx, op.Op)
		}
	}

	cp.Version++
	cp.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := cp.Validate(); err != nil {
		return nil, err
	}
	return cp, nil
}

func resolvePatchBlockInput(blk *DocIRBlock, md string) (*DocIRBlock, error) {
	if blk != nil {
		return blk, nil
	}
	if strings.TrimSpace(md) != "" {
		parsed, err := ParseFdbDocMarkdown(md)
		if err != nil {
			return nil, fmt.Errorf("parse block markdown: %w", err)
		}
		tree := parsed.ToTreeBlocks()
		if len(tree) == 0 {
			return nil, errors.New("markdown fragment produced no blocks")
		}
		return &tree[0], nil
	}
	return nil, errors.New("provide block object or markdown fragment")
}

func insertTreeChildren(doc *DocDocument, parentID string, children []DocIRBlock, genID func(string) string) error {
	keys, err := GenerateNKeysBetween("", "", len(children))
	if err != nil {
		return err
	}
	for i, ch := range children {
		explicit := strings.TrimSpace(ch.ID) != ""
		id := genID(ch.ID)
		doc.Blocks[id] = &DocBlock{
			ID:         id,
			ParentID:   parentID,
			SortKey:    keys[i],
			Type:       ch.Type,
			Props:      cloneMap(ch.Props),
			Inlines:    cloneInlines(ch.Inlines),
			Rows:       cloneTableRows(ch.Rows),
			Version:    1,
			ExplicitID: explicit,
		}
		if len(ch.Children) > 0 {
			if err := insertTreeChildren(doc, id, ch.Children, genID); err != nil {
				return err
			}
		}
	}
	return nil
}

func deleteSubtreeChildren(doc *DocDocument, parentID string) {
	for _, ch := range doc.ChildrenOf(parentID) {
		deleteSubtreeChildren(doc, ch.ID)
		delete(doc.Blocks, ch.ID)
	}
}

func isDescendantOf(doc *DocDocument, candidateID, ancestorID string) bool {
	cur := candidateID
	seen := make(map[string]bool)
	for cur != "" && cur != doc.RootID && !seen[cur] {
		if cur == ancestorID {
			return true
		}
		seen[cur] = true
		b, ok := doc.Blocks[cur]
		if !ok {
			return false
		}
		cur = b.ParentID
	}
	return false
}

// ContentSHA256 computes a deterministic SHA-256 hex digest of the serialized .fdbdoc.md.
func (d *DocDocument) ContentSHA256() string {
	md, err := SerializeFdbDocMarkdown(d)
	if err != nil {
		raw, _ := json.Marshal(d)
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256([]byte(md))
	return hex.EncodeToString(sum[:])
}

// DefaultSampleMarkdown returns the built-in offline showcase .fdbdoc.md document.
func DefaultSampleMarkdown() string {
	return `---
fdb_schema: fdb.docir/v2
doc_id: doc_q3_arch_review
title: Q3 产品架构评审
language: zh-CN
---

# Q3 产品架构评审 <!-- #blk_h1_title -->

欢迎使用 **FDBase 富块文档工作台**（` + "`ext-doc`" + `）。普通正文保持纯净 *GFM Markdown*，支持标准 [块级引用链接](fdb://eng/vfs/file/docs/architecture.fdbdoc.md#block:blk_h1_title) 与零锁定 Git Diff。

:::callout{tone="warning" icon="alert" id="blk_call_rules"}
这里支持**完整的嵌套富文本**与子块列表：

- 纯 Go 静态侧车，零 Node.js 运行时依赖
- 所有多维表嵌入统一走 ` + "`fld_*`" + ` 不可变字段键
:::

## 里程碑与性能目标 <!-- #blk_h2_plan -->

:::columns{ratios="60,40" id="blk_cols_main"}
::::column
### 左栏：MVP 交付清单 <!-- #blk_h3_left -->

- [x] 完成扁平 Block Map 与 Base62 Fractional Indexing
- [x] 落地 .fdbdoc.md 双向无损编解码器
- [ ] 开启 V1 实时协同房间（Hot CRDT）
::::
::::column
:::toggle{summary="点击展开核心性能指标" open="true" id="blk_tog_sla"}
| 场景 | 目标 P95 |
| :--- | ---: |
| 1,000 块首屏渲染 | < 120 ms |
| 中文 IME 击键延迟 | < 16 ms |
:::
::::
:::

## 关联数据与代码示例 <!-- #blk_h2_embed -->

:::embed{uri="fdb://eng/tables/view/tbl_roadmap_kanban" height="360" id="blk_emb_roadmap"}
> [内嵌看板：Q3 研发路线图 · 12 条进行中任务]
:::

` + "```go\npackage main\n\nfunc main() {\n\t// FDBase ext-doc pure Apache-2.0 sidecar\n}\n```" + `
`
}

// DefaultSampleDoc returns the parsed default showcase DocDocument.
func DefaultSampleDoc() *DocDocument {
	doc, err := ParseFdbDocMarkdown(DefaultSampleMarkdown())
	if err != nil {
		return &DocDocument{
			Schema:   DocIRSchemaV2,
			DocID:    "doc_default",
			Title:    "Untitled Document",
			Language: "zh-CN",
			Space:    "eng",
			RelPath:  "docs/welcome.fdbdoc.md",
			Version:  1,
			RootID:   RootBlockID,
			Blocks:   map[string]*DocBlock{},
		}
	}
	doc.Space = "eng"
	doc.RelPath = "docs/q3-arch-review.fdbdoc.md"
	doc.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return doc
}

// --- Shared Small Helpers ---

func propInt(props map[string]any, key string) (int, bool) {
	if props == nil {
		return 0, false
	}
	v, ok := props[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.Trunc(n) != n {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

func toFloatSlice(v any) ([]float64, bool) {
	switch s := v.(type) {
	case []float64:
		return s, true
	case []any:
		out := make([]float64, 0, len(s))
		for _, item := range s {
			switch n := item.(type) {
			case float64:
				out = append(out, n)
			case int:
				out = append(out, float64(n))
			default:
				return nil, false
			}
		}
		return out, true
	default:
		return nil, false
	}
}

func cloneMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func cloneInlines(in []Inline) []Inline {
	if len(in) == 0 {
		return nil
	}
	out := make([]Inline, len(in))
	for i, span := range in {
		cp := span
		if len(span.Marks) > 0 {
			cp.Marks = append([]Mark(nil), span.Marks...)
		}
		out[i] = cp
	}
	return out
}

func cloneTableRows(in []TableRow) []TableRow {
	if len(in) == 0 {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	var out []TableRow
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
