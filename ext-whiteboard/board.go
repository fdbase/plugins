package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	DefaultPluginSlug    = "ext-whiteboard"
	DefaultPluginVersion = "0.1.0"

	ModeExcalidraw = "excalidraw"
	ModeSpatial    = "spatial"

	ExcalidrawType     = "excalidraw"
	ExcalidrawVersion  = 2
	ExcalidrawSource   = "fdbase-ext-whiteboard"
	SpatialBoardSchema = "fdb.board/v1"

	DefaultMaxElements = 2000
	HardMaxElements    = 10000
	DefaultSVGPadding  = 32
)

// ExcalidrawRoundness describes Excalidraw element corner rounding.
type ExcalidrawRoundness struct {
	Type  int     `json:"type"`
	Value float64 `json:"value,omitempty"`
}

// ExcalidrawBinding attaches an arrow/line endpoint to a shape element.
type ExcalidrawBinding struct {
	ElementID string  `json:"elementId"`
	Focus     float64 `json:"focus"`
	Gap       float64 `json:"gap"`
}

// ExcalidrawBoundElement references a text label or arrow bound to a container shape.
type ExcalidrawBoundElement struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// ExcalidrawElement represents a standard Excalidraw v2 JSON element.
type ExcalidrawElement struct {
	ID              string                   `json:"id"`
	Type            string                   `json:"type"`
	X               float64                  `json:"x"`
	Y               float64                  `json:"y"`
	Width           float64                  `json:"width"`
	Height          float64                  `json:"height"`
	Angle           float64                  `json:"angle"`
	StrokeColor     string                   `json:"strokeColor,omitempty"`
	BackgroundColor string                   `json:"backgroundColor,omitempty"`
	FillStyle       string                   `json:"fillStyle,omitempty"`
	StrokeWidth     float64                  `json:"strokeWidth,omitempty"`
	StrokeStyle     string                   `json:"strokeStyle,omitempty"`
	Roughness       int                      `json:"roughness"`
	Opacity         int                      `json:"opacity,omitempty"`
	Roundness       *ExcalidrawRoundness     `json:"roundness,omitempty"`
	Points          [][2]float64             `json:"points,omitempty"`
	Text            string                   `json:"text,omitempty"`
	OriginalText    string                   `json:"originalText,omitempty"`
	FontSize        float64                  `json:"fontSize,omitempty"`
	FontFamily      int                      `json:"fontFamily,omitempty"`
	TextAlign       string                   `json:"textAlign,omitempty"`
	VerticalAlign   string                   `json:"verticalAlign,omitempty"`
	ContainerID     string                   `json:"containerId,omitempty"`
	FrameID         string                   `json:"frameId,omitempty"`
	GroupIDs        []string                 `json:"groupIds,omitempty"`
	Link            string                   `json:"link,omitempty"`
	Name            string                   `json:"name,omitempty"`
	StartBinding    *ExcalidrawBinding       `json:"startBinding,omitempty"`
	EndBinding      *ExcalidrawBinding       `json:"endBinding,omitempty"`
	StartArrowhead  string                   `json:"startArrowhead,omitempty"`
	EndArrowhead    string                   `json:"endArrowhead,omitempty"`
	BoundElements   []ExcalidrawBoundElement `json:"boundElements,omitempty"`
	IsDeleted       bool                     `json:"isDeleted,omitempty"`
	Version         int                      `json:"version,omitempty"`
	Seed            int64                    `json:"seed,omitempty"`
}

// ExcalidrawDoc models a standard `.excalidraw` JSON file (Mode A: Freehand Sketch).
type ExcalidrawDoc struct {
	Type     string              `json:"type"`
	Version  int                 `json:"version"`
	Source   string              `json:"source,omitempty"`
	Elements []ExcalidrawElement `json:"elements"`
	AppState map[string]any      `json:"appState,omitempty"`
	Files    map[string]any      `json:"files,omitempty"`
}

// SpatialViewport stores infinite-canvas pan and zoom coordinates.
type SpatialViewport struct {
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Zoom float64 `json:"zoom"`
}

// SpatialFrame groups spatial canvas nodes under a named frame with a `#frame:<id>` anchor.
type SpatialFrame struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	X           float64 `json:"x"`
	Y           float64 `json:"y"`
	W           float64 `json:"w"`
	H           float64 `json:"h"`
	ColorToken  string  `json:"color_token,omitempty"`
	Description string  `json:"description,omitempty"`
}

// SpatialNode represents a positioned card on a `.fdbboard.json` spatial knowledge canvas.
type SpatialNode struct {
	ID         string         `json:"id"`
	Kind       string         `json:"kind"` // note | doc_ref | table_ref | slide_ref | entity
	Title      string         `json:"title"`
	Content    string         `json:"content,omitempty"`
	X          float64        `json:"x"`
	Y          float64        `json:"y"`
	W          float64        `json:"w"`
	H          float64        `json:"h"`
	FrameID    string         `json:"frame_id,omitempty"`
	TargetURI  string         `json:"target_uri,omitempty"`
	ColorToken string         `json:"color_token,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
}

// SpatialEdge connects two nodes (or frames) on a `.fdbboard.json` spatial canvas.
type SpatialEdge struct {
	ID       string `json:"id"`
	From     string `json:"from"`
	To       string `json:"to"`
	Label    string `json:"label,omitempty"`
	Style    string `json:"style,omitempty"` // solid | dashed | thick
	ArrowEnd bool   `json:"arrow_end"`
}

// SpatialBoard models a `.fdbboard.json` spatial knowledge canvas (Mode B).
type SpatialBoard struct {
	Schema    string          `json:"schema"`
	ID        string          `json:"id,omitempty"`
	Title     string          `json:"title,omitempty"`
	Space     string          `json:"space,omitempty"`
	RelPath   string          `json:"rel_path,omitempty"`
	Viewport  SpatialViewport `json:"viewport"`
	Frames    []SpatialFrame  `json:"frames"`
	Nodes     []SpatialNode   `json:"nodes"`
	Edges     []SpatialEdge   `json:"edges"`
	UpdatedAt string          `json:"updated_at,omitempty"`
}

// BoardRecord stores a persisted dual-mode whiteboard inside the plugin store.
type BoardRecord struct {
	ID         string         `json:"id"`
	Title      string         `json:"title"`
	Mode       string         `json:"mode"` // excalidraw | spatial
	Space      string         `json:"space,omitempty"`
	RelPath    string         `json:"rel_path,omitempty"`
	Excalidraw *ExcalidrawDoc `json:"excalidraw,omitempty"`
	Spatial    *SpatialBoard  `json:"spatial,omitempty"`
	CreatedAt  string         `json:"created_at"`
	UpdatedAt  string         `json:"updated_at"`
}

// BoardSummary is returned by list endpoints.
type BoardSummary struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Mode         string `json:"mode"`
	Space        string `json:"space,omitempty"`
	RelPath      string `json:"rel_path,omitempty"`
	ElementCount int    `json:"element_count"`
	FrameCount   int    `json:"frame_count"`
	UpdatedAt    string `json:"updated_at"`
}

// IsValidExcalidrawElementType reports whether t is a supported Excalidraw element type.
func IsValidExcalidrawElementType(t string) bool {
	switch t {
	case "rectangle", "diamond", "ellipse", "arrow", "line", "text", "freedraw", "frame":
		return true
	default:
		return false
	}
}

// IsValidSpatialNodeKind reports whether k is a supported spatial node kind.
func IsValidSpatialNodeKind(k string) bool {
	switch k {
	case "note", "doc_ref", "table_ref", "slide_ref", "entity":
		return true
	default:
		return false
	}
}

func isFinite(vals ...float64) bool {
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

// isValidSafeID checks non-empty safe identifiers (frames, elements, nodes, boards).
func isValidSafeID(id string) bool {
	n := len(id)
	if n == 0 || n > 64 {
		return false
	}
	for i := 0; i < n; i++ {
		c := id[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isNum := c >= '0' && c <= '9'
		if !isAlpha && !isNum && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return id != "." && id != ".." && !strings.Contains(id, "..")
}

// isValidSpaceSlug matches ^[a-z0-9][a-z0-9_-]{0,63}$.
func isValidSpaceSlug(s string) bool {
	n := len(s)
	if n == 0 || n > 64 {
		return false
	}
	for i := 0; i < n; i++ {
		c := s[i]
		isLowerAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 && !isLowerAlnum {
			return false
		}
		if !isLowerAlnum && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func validateRelPath(relPath string) error {
	if strings.TrimSpace(relPath) == "" {
		return errors.New("relPath must not be empty")
	}
	if strings.HasPrefix(relPath, "/") || strings.ContainsAny(relPath, "\\#\x00\r\n") {
		return fmt.Errorf("invalid relPath %q: must be clean relative path", relPath)
	}
	lower := strings.ToLower(relPath)
	if strings.Contains(lower, "%2e") || strings.Contains(relPath, ":..:") {
		return fmt.Errorf("invalid relPath %q: traversal sequence forbidden", relPath)
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid relPath %q: empty or dot segment forbidden", relPath)
		}
	}
	if unesc, err := url.PathUnescape(relPath); err == nil {
		if strings.Contains(unesc, "..") || strings.ContainsAny(unesc, "\\#\x00") {
			return fmt.Errorf("invalid relPath %q: decoded traversal forbidden", relPath)
		}
	}
	if cleaned := path.Clean(relPath); cleaned != relPath || strings.HasPrefix(cleaned, "..") {
		return fmt.Errorf("invalid relPath %q: non-canonical relative path", relPath)
	}
	return nil
}

// FrameAnchorURI builds and validates the canonical whiteboard frame anchor URI:
//
//	fdb://<space>/vfs/file/<relPath>#frame:<frameID>
func FrameAnchorURI(space, relPath, frameID string) (string, error) {
	space = strings.TrimSpace(space)
	relPath = strings.TrimSpace(relPath)
	frameID = strings.TrimSpace(frameID)

	if !isValidSpaceSlug(space) {
		return "", fmt.Errorf("invalid space %q: expected ^[a-z0-9][a-z0-9_-]{0,63}$", space)
	}
	if err := validateRelPath(relPath); err != nil {
		return "", err
	}
	if !isValidSafeID(frameID) {
		return "", fmt.Errorf("invalid frameID %q: expected safe identifier without path traversal", frameID)
	}
	uri := fmt.Sprintf("fdb://%s/vfs/file/%s#frame:%s", space, relPath, frameID)
	if err := ValidateFDBURI(uri); err != nil {
		return "", err
	}
	return uri, nil
}

// ParseFrameAnchorURI parses and strictly validates a `fdb://<space>/vfs/file/<relPath>#frame:<frameID>` URI.
func ParseFrameAnchorURI(raw string) (space, relPath, frameID string, err error) {
	if err := ValidateFDBURI(raw); err != nil {
		return "", "", "", err
	}
	u, err := extsdk.ParseURI(raw)
	if err != nil {
		return "", "", "", err
	}
	if u.Provider != "vfs" || u.Kind != "file" {
		return "", "", "", fmt.Errorf("expected vfs/file resource URI, got %s/%s", u.Provider, u.Kind)
	}
	if !strings.HasPrefix(u.Anchor, "frame:") {
		return "", "", "", fmt.Errorf("expected #frame:<frameId> anchor, got %q", u.Anchor)
	}
	fid := strings.TrimPrefix(u.Anchor, "frame:")
	if !isValidSafeID(fid) {
		return "", "", "", fmt.Errorf("invalid frame anchor id %q", fid)
	}
	if err := validateRelPath(u.ResourceID); err != nil {
		return "", "", "", err
	}
	return u.Space, u.ResourceID, fid, nil
}

// ValidateFDBURI strictly validates an `fdb://` canonical URI, matching open-office-kit parity vectors.
func ValidateFDBURI(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, extsdk.URIScheme) {
		return fmt.Errorf("invalid fdb URI %q: must start with fdb://", raw)
	}
	if strings.Count(trimmed, "#") > 1 {
		return fmt.Errorf("invalid fdb URI %q: multiple '#' fragments forbidden", raw)
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "%2e") || strings.Contains(trimmed, ":..:") {
		return fmt.Errorf("invalid fdb URI %q: path traversal sequence forbidden", raw)
	}
	u, err := extsdk.ParseURI(trimmed)
	if err != nil {
		return err
	}
	if u.Anchor != "" {
		if idx := strings.IndexByte(u.Anchor, ':'); idx >= 0 {
			kind := u.Anchor[:idx]
			target := u.Anchor[idx+1:]
			if strings.TrimSpace(target) == "" {
				return fmt.Errorf("invalid fdb URI %q: empty anchor target for %q", raw, kind)
			}
			if kind == "frame" && !isValidSafeID(target) {
				return fmt.Errorf("invalid fdb URI %q: unsafe frame anchor %q", raw, target)
			}
		}
	}
	return nil
}

func validateElementLink(link string) error {
	trimmed := strings.TrimSpace(link)
	if trimmed == "" {
		return nil
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "vbscript:") || strings.HasPrefix(lower, "data:") {
		return fmt.Errorf("forbidden link scheme in %q", link)
	}
	if strings.HasPrefix(trimmed, extsdk.URIScheme) {
		return ValidateFDBURI(trimmed)
	}
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.Host == "" {
			return fmt.Errorf("invalid http(s) link %q", link)
		}
		return nil
	}
	return fmt.Errorf("unsupported link scheme in %q (allowed: fdb://, https://, http://)", link)
}

// NormalizeExcalidraw populates default Excalidraw v2 metadata and element visual defaults.
func NormalizeExcalidraw(doc *ExcalidrawDoc) {
	if doc == nil {
		return
	}
	if doc.Type == "" {
		doc.Type = ExcalidrawType
	}
	if doc.Version == 0 {
		doc.Version = ExcalidrawVersion
	}
	if doc.Source == "" {
		doc.Source = ExcalidrawSource
	}
	if doc.Elements == nil {
		doc.Elements = []ExcalidrawElement{}
	}
	for i := range doc.Elements {
		el := &doc.Elements[i]
		if el.Opacity == 0 {
			el.Opacity = 100
		}
		if el.StrokeWidth == 0 {
			el.StrokeWidth = 2
		}
		if el.StrokeStyle == "" {
			el.StrokeStyle = "solid"
		}
		if el.FillStyle == "" {
			el.FillStyle = "solid"
		}
		if el.Version == 0 {
			el.Version = 1
		}
		if el.Type == "text" {
			if el.FontSize == 0 {
				el.FontSize = 16
			}
			if el.OriginalText == "" {
				el.OriginalText = el.Text
			}
		}
		if el.Type == "arrow" && el.EndArrowhead == "" {
			el.EndArrowhead = "arrow"
		}
	}
}

// ValidateExcalidraw validates an Excalidraw document against schema, geometry, and link safety rules.
func ValidateExcalidraw(doc *ExcalidrawDoc, maxElements int) error {
	if doc == nil {
		return errors.New("excalidraw document is nil")
	}
	if doc.Type != ExcalidrawType {
		return fmt.Errorf("invalid excalidraw type %q: expected %q", doc.Type, ExcalidrawType)
	}
	if doc.Version < 1 {
		return fmt.Errorf("invalid excalidraw version %d: expected >= 1", doc.Version)
	}
	if maxElements <= 0 {
		maxElements = DefaultMaxElements
	}
	if len(doc.Elements) > maxElements {
		return fmt.Errorf("excalidraw element count %d exceeds limit %d", len(doc.Elements), maxElements)
	}
	seenIDs := make(map[string]bool, len(doc.Elements))
	for i, el := range doc.Elements {
		if !isValidSafeID(el.ID) {
			return fmt.Errorf("elements[%d]: invalid id %q", i, el.ID)
		}
		if seenIDs[el.ID] {
			return fmt.Errorf("elements[%d]: duplicate id %q", i, el.ID)
		}
		seenIDs[el.ID] = true

		if !IsValidExcalidrawElementType(el.Type) {
			return fmt.Errorf("elements[%d] (%s): unsupported type %q", i, el.ID, el.Type)
		}
		if !isFinite(el.X, el.Y, el.Width, el.Height, el.Angle, el.StrokeWidth, el.FontSize) {
			return fmt.Errorf("elements[%d] (%s): non-finite geometry", i, el.ID)
		}
		if el.Opacity < 0 || el.Opacity > 100 {
			return fmt.Errorf("elements[%d] (%s): opacity %d out of 0..100", i, el.ID, el.Opacity)
		}
		if el.Roughness < 0 || el.Roughness > 2 {
			return fmt.Errorf("elements[%d] (%s): roughness %d out of 0..2", i, el.ID, el.Roughness)
		}
		for j, pt := range el.Points {
			if !isFinite(pt[0], pt[1]) {
				return fmt.Errorf("elements[%d] (%s): non-finite point[%d]", i, el.ID, j)
			}
		}
		if err := validateElementLink(el.Link); err != nil {
			return fmt.Errorf("elements[%d] (%s): %w", i, el.ID, err)
		}
	}
	return nil
}

// NormalizeSpatialBoard fills default schema, viewport, and slices on a SpatialBoard.
func NormalizeSpatialBoard(b *SpatialBoard) {
	if b == nil {
		return
	}
	if b.Schema == "" {
		b.Schema = SpatialBoardSchema
	}
	if b.Viewport.Zoom == 0 {
		b.Viewport.Zoom = 1.0
	}
	if b.Frames == nil {
		b.Frames = []SpatialFrame{}
	}
	if b.Nodes == nil {
		b.Nodes = []SpatialNode{}
	}
	if b.Edges == nil {
		b.Edges = []SpatialEdge{}
	}
	for i := range b.Edges {
		if b.Edges[i].Style == "" {
			b.Edges[i].Style = "solid"
		}
	}
}

// ValidateSpatialBoard validates a `.fdbboard.json` spatial knowledge canvas.
func ValidateSpatialBoard(b *SpatialBoard, maxElements int) error {
	if b == nil {
		return errors.New("spatial board is nil")
	}
	if b.Schema != SpatialBoardSchema {
		return fmt.Errorf("invalid spatial board schema %q: expected %q", b.Schema, SpatialBoardSchema)
	}
	if !isFinite(b.Viewport.X, b.Viewport.Y, b.Viewport.Zoom) || b.Viewport.Zoom <= 0 || b.Viewport.Zoom > 16 {
		return fmt.Errorf("invalid viewport zoom %v: expected (0, 16]", b.Viewport.Zoom)
	}
	if maxElements <= 0 {
		maxElements = DefaultMaxElements
	}
	if len(b.Frames)+len(b.Nodes)+len(b.Edges) > maxElements {
		return fmt.Errorf("spatial board item count %d exceeds limit %d", len(b.Frames)+len(b.Nodes)+len(b.Edges), maxElements)
	}
	if b.Space != "" && !isValidSpaceSlug(b.Space) {
		return fmt.Errorf("invalid space %q", b.Space)
	}
	if b.RelPath != "" {
		if err := validateRelPath(b.RelPath); err != nil {
			return err
		}
	}

	frameIDs := make(map[string]bool, len(b.Frames))
	for i, f := range b.Frames {
		if !isValidSafeID(f.ID) {
			return fmt.Errorf("frames[%d]: invalid id %q", i, f.ID)
		}
		if frameIDs[f.ID] {
			return fmt.Errorf("frames[%d]: duplicate id %q", i, f.ID)
		}
		if !isFinite(f.X, f.Y, f.W, f.H) || f.W <= 0 || f.H <= 0 {
			return fmt.Errorf("frames[%d] (%s): invalid geometry", i, f.ID)
		}
		frameIDs[f.ID] = true
	}

	nodeIDs := make(map[string]bool, len(b.Nodes))
	for i, n := range b.Nodes {
		if !isValidSafeID(n.ID) {
			return fmt.Errorf("nodes[%d]: invalid id %q", i, n.ID)
		}
		if nodeIDs[n.ID] {
			return fmt.Errorf("nodes[%d]: duplicate id %q", i, n.ID)
		}
		if !IsValidSpatialNodeKind(n.Kind) {
			return fmt.Errorf("nodes[%d] (%s): unsupported kind %q", i, n.ID, n.Kind)
		}
		if !isFinite(n.X, n.Y, n.W, n.H) || n.W <= 0 || n.H <= 0 {
			return fmt.Errorf("nodes[%d] (%s): invalid geometry", i, n.ID)
		}
		if n.FrameID != "" && !frameIDs[n.FrameID] {
			return fmt.Errorf("nodes[%d] (%s): unknown frame_id %q", i, n.ID, n.FrameID)
		}
		isRefKind := n.Kind == "doc_ref" || n.Kind == "table_ref" || n.Kind == "slide_ref"
		if isRefKind && strings.TrimSpace(n.TargetURI) == "" {
			return fmt.Errorf("nodes[%d] (%s): kind %q requires target_uri", i, n.ID, n.Kind)
		}
		if strings.TrimSpace(n.TargetURI) != "" {
			if err := ValidateFDBURI(n.TargetURI); err != nil {
				return fmt.Errorf("nodes[%d] (%s): %w", i, n.ID, err)
			}
		}
		nodeIDs[n.ID] = true
	}

	edgeIDs := make(map[string]bool, len(b.Edges))
	for i, e := range b.Edges {
		if !isValidSafeID(e.ID) {
			return fmt.Errorf("edges[%d]: invalid id %q", i, e.ID)
		}
		if edgeIDs[e.ID] {
			return fmt.Errorf("edges[%d]: duplicate id %q", i, e.ID)
		}
		if !nodeIDs[e.From] && !frameIDs[e.From] {
			return fmt.Errorf("edges[%d] (%s): unknown from target %q", i, e.ID, e.From)
		}
		if !nodeIDs[e.To] && !frameIDs[e.To] {
			return fmt.Errorf("edges[%d] (%s): unknown to target %q", i, e.ID, e.To)
		}
		if e.Style != "" && e.Style != "solid" && e.Style != "dashed" && e.Style != "thick" {
			return fmt.Errorf("edges[%d] (%s): unsupported style %q", i, e.ID, e.Style)
		}
		edgeIDs[e.ID] = true
	}
	return nil
}

// DetectAndParseBoard parses raw JSON as either `.excalidraw` (Mode A) or `.fdbboard.json` (Mode B).
func DetectAndParseBoard(raw []byte, maxElements int) (mode string, ex *ExcalidrawDoc, sp *SpatialBoard, err error) {
	var probe struct {
		Type   string `json:"type"`
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return "", nil, nil, fmt.Errorf("parse board json: %w", err)
	}
	switch {
	case probe.Type == ExcalidrawType:
		var doc ExcalidrawDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			return "", nil, nil, fmt.Errorf("parse excalidraw document: %w", err)
		}
		NormalizeExcalidraw(&doc)
		if err := ValidateExcalidraw(&doc, maxElements); err != nil {
			return "", nil, nil, err
		}
		return ModeExcalidraw, &doc, nil, nil
	case probe.Schema == SpatialBoardSchema:
		var b SpatialBoard
		if err := json.Unmarshal(raw, &b); err != nil {
			return "", nil, nil, fmt.Errorf("parse spatial board: %w", err)
		}
		NormalizeSpatialBoard(&b)
		if err := ValidateSpatialBoard(&b, maxElements); err != nil {
			return "", nil, nil, err
		}
		return ModeSpatial, nil, &b, nil
	default:
		return "", nil, nil, fmt.Errorf("unrecognized board format (expected type=%q or schema=%q)", ExcalidrawType, SpatialBoardSchema)
	}
}

// ExtractFDBReferences returns deduplicated, sorted fdb:// URIs referenced in a board.
func ExtractFDBReferences(ex *ExcalidrawDoc, sp *SpatialBoard) []string {
	set := make(map[string]struct{})
	if ex != nil {
		for _, el := range ex.Elements {
			if el.IsDeleted {
				continue
			}
			if strings.HasPrefix(el.Link, extsdk.URIScheme) {
				set[el.Link] = struct{}{}
			}
		}
	}
	if sp != nil {
		for _, n := range sp.Nodes {
			if strings.HasPrefix(n.TargetURI, extsdk.URIScheme) {
				set[n.TargetURI] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for uri := range set {
		out = append(out, uri)
	}
	sort.Strings(out)
	return out
}

// SpatialFrameAnchors returns canonical `#frame:<frameId>` anchor URIs for every frame in a board.
func SpatialFrameAnchors(space, relPath string, frames []SpatialFrame) map[string]string {
	if space == "" {
		space = "workspace"
	}
	if relPath == "" {
		relPath = "boards/canvas.fdbboard.json"
	}
	out := make(map[string]string, len(frames))
	for _, f := range frames {
		if uri, err := FrameAnchorURI(space, relPath, f.ID); err == nil {
			out[f.ID] = uri
		}
	}
	return out
}

// ExcalidrawFrameAnchors returns canonical `#frame:<frameId>` anchor URIs for frame elements.
func ExcalidrawFrameAnchors(space, relPath string, doc *ExcalidrawDoc) map[string]string {
	if doc == nil {
		return map[string]string{}
	}
	if space == "" {
		space = "workspace"
	}
	if relPath == "" {
		relPath = "boards/sketch.excalidraw"
	}
	out := make(map[string]string)
	for _, el := range doc.Elements {
		if el.IsDeleted || el.Type != "frame" {
			continue
		}
		if uri, err := FrameAnchorURI(space, relPath, el.ID); err == nil {
			out[el.ID] = uri
		}
	}
	return out
}

// BoardStore is a concurrency-safe in-memory whiteboard repository with built-in offline demos.
type BoardStore struct {
	mu          sync.RWMutex
	boards      map[string]*BoardRecord
	maxElements int
	now         func() time.Time
}

// NewBoardStore initializes the store with dual-mode offline demo boards.
func NewBoardStore(maxElements int, nowFn func() time.Time) *BoardStore {
	if maxElements <= 0 {
		maxElements = DefaultMaxElements
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	s := &BoardStore{
		boards:      make(map[string]*BoardRecord),
		maxElements: maxElements,
		now:         nowFn,
	}
	s.seedOfflineDemos()
	return s
}

func (s *BoardStore) seedOfflineDemos() {
	ts := s.now().UTC().Format(time.RFC3339)

	// Built-in Mode A demo: Mermaid-generated architecture diagram (.excalidraw).
	demoMermaid := `flowchart LR
  subgraph L1["L1 宿主底座 (Host Shell)"]
    Shell["SandboxedSlotIframe"]
    Bus["MessageChannel RPC"]
    Shell --> Bus
  end
  subgraph L2["L2 ext-whiteboard Sidecar"]
    Wire(("ext/wire v2"))
    Mermaid{Mermaid 转换器}
    SVG["矢量 SVG 导出"]
    ToneIR["Mobile Tone IR"]
    Bus -->|api_proxy| Wire
    Wire --> Mermaid
    Mermaid --> SVG
    Wire -.->|mobile| ToneIR
  end`
	demoEx, _, err := MermaidToExcalidraw(demoMermaid, MermaidOptions{Roughness: 1})
	if err == nil && demoEx != nil {
		// Attach a canonical fdb:// resource link to the first shape for interactive jump demo.
		for i := range demoEx.Elements {
			if demoEx.Elements[i].Type == "rectangle" {
				demoEx.Elements[i].Link = "fdb://eng/vfs/file/docs/whiteboard-arch.fdbdoc.md#block:blk_arch_01"
				break
			}
		}
		s.boards["demo-arch"] = &BoardRecord{
			ID:         "demo-arch",
			Title:      "系统架构草图示例 (.excalidraw)",
			Mode:       ModeExcalidraw,
			Space:      "eng",
			RelPath:    "boards/arch-sketch.excalidraw",
			Excalidraw: demoEx,
			CreatedAt:  ts,
			UpdatedAt:  ts,
		}
	}

	// Built-in Mode B demo: Spatial Knowledge Canvas (.fdbboard.json).
	demoSpatial := &SpatialBoard{
		Schema:  SpatialBoardSchema,
		ID:      "demo-canvas",
		Title:   "Q4 产品发布空间画布 (.fdbboard.json)",
		Space:   "product",
		RelPath: "boards/q4-launch.fdbboard.json",
		Viewport: SpatialViewport{
			X:    0,
			Y:    0,
			Zoom: 1.0,
		},
		Frames: []SpatialFrame{
			{
				ID:          "frm_spec",
				Title:       "产品方案与真源",
				X:           40,
				Y:           40,
				W:           360,
				H:           320,
				ColorToken:  "accent",
				Description: "核心 PRD 文档与报价多维表引用",
			},
			{
				ID:          "frm_review",
				Title:       "评审汇报与交付",
				X:           460,
				Y:           40,
				W:           360,
				H:           320,
				ColorToken:  "success",
				Description: "演示卡片、本体里程碑与风险备忘",
			},
		},
		Nodes: []SpatialNode{
			{
				ID:        "node_doc_prd",
				Kind:      "doc_ref",
				Title:     "Q4 双模白板架构方案",
				Content:   "Excalidraw 自由草图 + 空间画布双模设计，零 tldraw 商业依赖。",
				X:         70,
				Y:         95,
				W:         300,
				H:         105,
				FrameID:   "frm_spec",
				TargetURI: "fdb://product/vfs/file/docs/whiteboard-prd.fdbdoc.md#block:blk_01",
			},
			{
				ID:        "node_tbl_milestones",
				Kind:      "table_ref",
				Title:     "发布里程碑多维表",
				Content:   "P0 验收门禁：Mermaid 布局、SVG 防 XSS、Tone IR 降级。",
				X:         70,
				Y:         225,
				W:         300,
				H:         105,
				FrameID:   "frm_spec",
				TargetURI: "fdb://product/tables/view/tbl_q4_milestones",
			},
			{
				ID:        "node_slide_deck",
				Kind:      "slide_ref",
				Title:     "Q4 经营与产品评审 Deck",
				Content:   "面向管理层的 10 页声明式卡片流汇报。",
				X:         490,
				Y:         95,
				W:         300,
				H:         105,
				FrameID:   "frm_review",
				TargetURI: "fdb://product/vfs/file/decks/q4-review.fdbslides.json#card:card_01",
			},
			{
				ID:        "node_note_risk",
				Kind:      "note",
				Title:     "离线安全备忘",
				Content:   "全离线 egressDomains=[]，严禁外链字体与 innerHTML。",
				X:         490,
				Y:         225,
				W:         300,
				H:         105,
				FrameID:   "frm_review",
			},
		},
		Edges: []SpatialEdge{
			{
				ID:       "edge_prd_deck",
				From:     "node_doc_prd",
				To:       "node_slide_deck",
				Label:    "提炼汇报",
				Style:    "solid",
				ArrowEnd: true,
			},
			{
				ID:       "edge_tbl_deck",
				From:     "node_tbl_milestones",
				To:       "node_slide_deck",
				Label:    "进度数据",
				Style:    "dashed",
				ArrowEnd: true,
			},
			{
				ID:       "edge_prd_note",
				From:     "node_doc_prd",
				To:       "node_note_risk",
				Label:    "合规约束",
				Style:    "solid",
				ArrowEnd: true,
			},
		},
		UpdatedAt: ts,
	}
	s.boards["demo-canvas"] = &BoardRecord{
		ID:        "demo-canvas",
		Title:     demoSpatial.Title,
		Mode:      ModeSpatial,
		Space:     demoSpatial.Space,
		RelPath:   demoSpatial.RelPath,
		Spatial:   demoSpatial,
		CreatedAt: ts,
		UpdatedAt: ts,
	}
}

// List returns sorted summaries of all boards.
func (s *BoardStore) List() []BoardSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]BoardSummary, 0, len(s.boards))
	for _, b := range s.boards {
		out = append(out, summarizeBoardRecord(b))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// Count returns total stored boards.
func (s *BoardStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.boards)
}

// Get returns a deep copy of a stored board.
func (s *BoardStore) Get(id string) (*BoardRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.boards[id]
	if !ok {
		return nil, false
	}
	return cloneBoardRecord(rec), true
}

// Save validates and stores a board record.
func (s *BoardStore) Save(rec *BoardRecord) (*BoardRecord, error) {
	if rec == nil {
		return nil, errors.New("board record is nil")
	}
	if !isValidSafeID(rec.ID) {
		return nil, fmt.Errorf("invalid board id %q", rec.ID)
	}
	if rec.Space != "" && !isValidSpaceSlug(rec.Space) {
		return nil, fmt.Errorf("invalid space %q", rec.Space)
	}
	if rec.RelPath != "" {
		if err := validateRelPath(rec.RelPath); err != nil {
			return nil, err
		}
	}

	switch rec.Mode {
	case ModeExcalidraw:
		if rec.Excalidraw == nil {
			rec.Excalidraw = &ExcalidrawDoc{Type: ExcalidrawType, Version: ExcalidrawVersion, Source: ExcalidrawSource}
		}
		NormalizeExcalidraw(rec.Excalidraw)
		if err := ValidateExcalidraw(rec.Excalidraw, s.maxElements); err != nil {
			return nil, err
		}
		rec.Spatial = nil
	case ModeSpatial:
		if rec.Spatial == nil {
			rec.Spatial = &SpatialBoard{Schema: SpatialBoardSchema, Viewport: SpatialViewport{Zoom: 1.0}}
		}
		rec.Spatial.ID = rec.ID
		if rec.Title != "" {
			rec.Spatial.Title = rec.Title
		}
		if rec.Space != "" {
			rec.Spatial.Space = rec.Space
		}
		if rec.RelPath != "" {
			rec.Spatial.RelPath = rec.RelPath
		}
		NormalizeSpatialBoard(rec.Spatial)
		if err := ValidateSpatialBoard(rec.Spatial, s.maxElements); err != nil {
			return nil, err
		}
		rec.Excalidraw = nil
	default:
		return nil, fmt.Errorf("unsupported board mode %q (expected %q or %q)", rec.Mode, ModeExcalidraw, ModeSpatial)
	}

	nowStr := s.now().UTC().Format(time.RFC3339)
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.boards[rec.ID]; ok && existing.CreatedAt != "" {
		rec.CreatedAt = existing.CreatedAt
	} else if rec.CreatedAt == "" {
		rec.CreatedAt = nowStr
	}
	rec.UpdatedAt = nowStr
	if rec.Spatial != nil {
		rec.Spatial.UpdatedAt = nowStr
	}
	stored := cloneBoardRecord(rec)
	s.boards[rec.ID] = stored
	return cloneBoardRecord(stored), nil
}

// UpsertSpatial applies frames, nodes, and edges updates to a SpatialBoard and validates the result.
func UpsertSpatial(board *SpatialBoard, frames []SpatialFrame, nodes []SpatialNode, edges []SpatialEdge, maxElements int) (*SpatialBoard, error) {
	if board == nil {
		return nil, errors.New("spatial board is nil")
	}
	// Clone before mutating so validation errors leave original untouched.
	raw, err := json.Marshal(board)
	if err != nil {
		return nil, err
	}
	var next SpatialBoard
	if err := json.Unmarshal(raw, &next); err != nil {
		return nil, err
	}
	NormalizeSpatialBoard(&next)

	frameIdx := make(map[string]int, len(next.Frames))
	for i, f := range next.Frames {
		frameIdx[f.ID] = i
	}
	for _, f := range frames {
		if idx, ok := frameIdx[f.ID]; ok {
			next.Frames[idx] = f
		} else {
			frameIdx[f.ID] = len(next.Frames)
			next.Frames = append(next.Frames, f)
		}
	}

	nodeIdx := make(map[string]int, len(next.Nodes))
	for i, n := range next.Nodes {
		nodeIdx[n.ID] = i
	}
	for _, n := range nodes {
		if idx, ok := nodeIdx[n.ID]; ok {
			next.Nodes[idx] = n
		} else {
			nodeIdx[n.ID] = len(next.Nodes)
			next.Nodes = append(next.Nodes, n)
		}
	}

	edgeIdx := make(map[string]int, len(next.Edges))
	for i, e := range next.Edges {
		edgeIdx[e.ID] = i
	}
	for _, e := range edges {
		if e.Style == "" {
			e.Style = "solid"
		}
		if idx, ok := edgeIdx[e.ID]; ok {
			next.Edges[idx] = e
		} else {
			edgeIdx[e.ID] = len(next.Edges)
			next.Edges = append(next.Edges, e)
		}
	}

	if err := ValidateSpatialBoard(&next, maxElements); err != nil {
		return nil, err
	}
	return &next, nil
}

func summarizeBoardRecord(rec *BoardRecord) BoardSummary {
	sum := BoardSummary{
		ID:        rec.ID,
		Title:     rec.Title,
		Mode:      rec.Mode,
		Space:     rec.Space,
		RelPath:   rec.RelPath,
		UpdatedAt: rec.UpdatedAt,
	}
	if rec.Excalidraw != nil {
		for _, el := range rec.Excalidraw.Elements {
			if el.IsDeleted {
				continue
			}
			sum.ElementCount++
			if el.Type == "frame" {
				sum.FrameCount++
			}
		}
	}
	if rec.Spatial != nil {
		sum.ElementCount = len(rec.Spatial.Nodes) + len(rec.Spatial.Edges)
		sum.FrameCount = len(rec.Spatial.Frames)
	}
	return sum
}

func cloneBoardRecord(rec *BoardRecord) *BoardRecord {
	raw, _ := json.Marshal(rec)
	var out BoardRecord
	_ = json.Unmarshal(raw, &out)
	return &out
}
