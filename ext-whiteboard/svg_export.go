package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
)

const (
	// SystemCJKFontStack uses strictly offline OS CJK sans-serif fonts (zero remote font links).
	SystemCJKFontStack = `-apple-system, BlinkMacSystemFont, "PingFang SC", "Noto Sans SC", "Microsoft YaHei", "Segoe UI", Roboto, sans-serif`
)

// SVGExportOptions controls SVG rendering geometry and styling.
type SVGExportOptions struct {
	Padding    float64
	Title      string
	Background string
}

// SVGMetrics summarizes the rendered SVG snapshot.
type SVGMetrics struct {
	Width        int `json:"width"`
	Height       int `json:"height"`
	ElementCount int `json:"element_count"`
}

var (
	safeHexColorRe  = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	safeRGBColorRe  = regexp.MustCompile(`^rgba?\(\s*\d{1,3}\s*,\s*\d{1,3}\s*,\s*\d{1,3}(?:\s*,\s*(?:0|1|0?\.\d+))?\s*\)$`)
	safeWordColorRe = regexp.MustCompile(`^[a-zA-Z]{3,20}$`)
)

func sanitizeSVGColor(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	lower := strings.ToLower(s)
	if lower == "transparent" || lower == "none" {
		return "none"
	}
	if safeHexColorRe.MatchString(s) || safeRGBColorRe.MatchString(s) || safeWordColorRe.MatchString(s) {
		return s
	}
	return fallback
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// ExportExcalidrawSVG renders an Excalidraw v2 document into a clean, XSS-free vector SVG snapshot.
func ExportExcalidrawSVG(doc *ExcalidrawDoc, opts SVGExportOptions) (string, SVGMetrics, error) {
	if doc == nil {
		return "", SVGMetrics{}, errors.New("excalidraw document is nil")
	}
	pad := opts.Padding
	if pad <= 0 {
		pad = DefaultSVGPadding
	}

	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	activeCount := 0

	updateBounds := func(x, y float64) {
		if x < minX {
			minX = x
		}
		if y < minY {
			minY = y
		}
		if x > maxX {
			maxX = x
		}
		if y > maxY {
			maxY = y
		}
	}

	byID := make(map[string]ExcalidrawElement, len(doc.Elements))
	for _, el := range doc.Elements {
		if el.IsDeleted {
			continue
		}
		activeCount++
		byID[el.ID] = el
		if len(el.Points) > 0 {
			for _, pt := range el.Points {
				updateBounds(el.X+pt[0], el.Y+pt[1])
			}
		} else {
			updateBounds(el.X, el.Y)
			updateBounds(el.X+el.Width, el.Y+el.Height)
		}
	}

	if activeCount == 0 {
		minX, minY, maxX, maxY = 0, 0, 640, 360
	}

	vx := math.Floor(minX - pad)
	vy := math.Floor(minY - pad)
	vw := math.Ceil((maxX - minX) + pad*2)
	vh := math.Ceil((maxY - minY) + pad*2)
	if vw < 200 {
		vw = 200
	}
	if vh < 120 {
		vh = 120
	}

	bg := sanitizeSVGColor(opts.Background, "#ffffff")
	if opts.Background == "" && doc.AppState != nil {
		if rawBG, ok := doc.AppState["viewBackgroundColor"].(string); ok {
			bg = sanitizeSVGColor(rawBG, "#ffffff")
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" viewBox="%.0f %.0f %.0f %.0f" role="img">`,
		vw, vh, vx, vy, vw, vh)
	b.WriteByte('\n')
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "FDBase Whiteboard Snapshot"
	}
	fmt.Fprintf(&b, `  <title>%s</title>`, xmlEscape(title))
	b.WriteByte('\n')
	b.WriteString(`  <defs>
    <marker id="wb-arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
      <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="#334155"/>
    </marker>
  </defs>
`)
	fmt.Fprintf(&b, `  <rect x="%.0f" y="%.0f" width="%.0f" height="%.0f" fill="%s"/>`, vx, vy, vw, vh, bg)
	b.WriteByte('\n')

	// Render frames first, then shapes/lines/freedraw, then text on top.
	renderPass := func(wantType func(string) bool) {
		for _, el := range doc.Elements {
			if el.IsDeleted || !wantType(el.Type) {
				continue
			}
			renderExcalidrawElementSVG(&b, el, byID)
		}
	}

	renderPass(func(t string) bool { return t == "frame" })
	renderPass(func(t string) bool { return t != "frame" && t != "text" })
	renderPass(func(t string) bool { return t == "text" })

	b.WriteString("</svg>\n")
	svg := b.String()
	if err := ValidateSafeSVG(svg); err != nil {
		return "", SVGMetrics{}, err
	}
	return svg, SVGMetrics{Width: int(vw), Height: int(vh), ElementCount: activeCount}, nil
}

func renderExcalidrawElementSVG(b *strings.Builder, el ExcalidrawElement, byID map[string]ExcalidrawElement) {
	stroke := sanitizeSVGColor(el.StrokeColor, "#1e293b")
	fill := sanitizeSVGColor(el.BackgroundColor, "none")
	sw := el.StrokeWidth
	if sw <= 0 {
		sw = 2
	}
	opacity := float64(el.Opacity) / 100.0
	if opacity <= 0 || opacity > 1 {
		opacity = 1
	}
	dashAttr := ""
	switch el.StrokeStyle {
	case "dashed":
		dashAttr = ` stroke-dasharray="8 5"`
	case "dotted":
		dashAttr = ` stroke-dasharray="2 4"`
	}

	switch el.Type {
	case "frame":
		fmt.Fprintf(b, `  <g opacity="%.2f">`, opacity)
		b.WriteByte('\n')
		fmt.Fprintf(b, `    <rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="10" fill="#f8fafc" fill-opacity="0.55" stroke="%s" stroke-width="%.1f" stroke-dasharray="6 4"/>`,
			el.X, el.Y, el.Width, el.Height, stroke, sw)
		b.WriteByte('\n')
		if strings.TrimSpace(el.Name) != "" {
			fmt.Fprintf(b, `    <text x="%.1f" y="%.1f" font-family="%s" font-size="13" font-weight="600" fill="#475569">%s</text>`,
				el.X+12, el.Y+20, xmlEscape(SystemCJKFontStack), xmlEscape(el.Name))
			b.WriteByte('\n')
		}
		b.WriteString("  </g>\n")

	case "rectangle":
		rx := 0.0
		if el.Roundness != nil && el.Roundness.Type > 0 {
			rx = 10.0
		}
		fmt.Fprintf(b, `  <rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="%.1f" fill="%s" stroke="%s" stroke-width="%.1f" opacity="%.2f"%s stroke-linejoin="round"/>`,
			el.X, el.Y, el.Width, el.Height, rx, fill, stroke, sw, opacity, dashAttr)
		b.WriteByte('\n')
		if el.Roughness > 0 {
			// Subtle second sketch pass for hand-drawn Excalidraw feel.
			j := float64((el.Seed%3)-1) * 1.1
			fmt.Fprintf(b, `  <rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="%.1f" fill="none" stroke="%s" stroke-width="%.1f" opacity="%.2f"%s/>`,
				el.X+j, el.Y-j, el.Width, el.Height, rx, stroke, math.Max(1, sw*0.65), opacity*0.5, dashAttr)
			b.WriteByte('\n')
		}

	case "diamond":
		cx, cy := el.X+el.Width/2, el.Y+el.Height/2
		pts := fmt.Sprintf("%.1f,%.1f %.1f,%.1f %.1f,%.1f %.1f,%.1f",
			cx, el.Y, el.X+el.Width, cy, cx, el.Y+el.Height, el.X, cy)
		fmt.Fprintf(b, `  <polygon points="%s" fill="%s" stroke="%s" stroke-width="%.1f" opacity="%.2f"%s stroke-linejoin="round"/>`,
			pts, fill, stroke, sw, opacity, dashAttr)
		b.WriteByte('\n')

	case "ellipse":
		cx, cy := el.X+el.Width/2, el.Y+el.Height/2
		rx, ry := math.Abs(el.Width)/2, math.Abs(el.Height)/2
		fmt.Fprintf(b, `  <ellipse cx="%.1f" cy="%.1f" rx="%.1f" ry="%.1f" fill="%s" stroke="%s" stroke-width="%.1f" opacity="%.2f"%s/>`,
			cx, cy, rx, ry, fill, stroke, sw, opacity, dashAttr)
		b.WriteByte('\n')

	case "line", "arrow":
		pts := el.Points
		if len(pts) < 2 {
			pts = [][2]float64{{0, 0}, {el.Width, el.Height}}
		}
		var pb strings.Builder
		for i, pt := range pts {
			if i > 0 {
				pb.WriteByte(' ')
			}
			fmt.Fprintf(&pb, "%.1f,%.1f", el.X+pt[0], el.Y+pt[1])
		}
		marker := ""
		if el.Type == "arrow" || el.EndArrowhead != "" {
			marker = ` marker-end="url(#wb-arrow)"`
		}
		fmt.Fprintf(b, `  <polyline points="%s" fill="none" stroke="%s" stroke-width="%.1f" opacity="%.2f"%s%s stroke-linecap="round" stroke-linejoin="round"/>`,
			pb.String(), stroke, sw, opacity, dashAttr, marker)
		b.WriteByte('\n')

	case "freedraw":
		if len(el.Points) == 0 {
			return
		}
		var d strings.Builder
		for i, pt := range el.Points {
			if i == 0 {
				fmt.Fprintf(&d, "M %.1f %.1f", el.X+pt[0], el.Y+pt[1])
			} else {
				fmt.Fprintf(&d, " L %.1f %.1f", el.X+pt[0], el.Y+pt[1])
			}
		}
		fmt.Fprintf(b, `  <path d="%s" fill="none" stroke="%s" stroke-width="%.1f" opacity="%.2f" stroke-linecap="round" stroke-linejoin="round"/>`,
			d.String(), stroke, sw, opacity)
		b.WriteByte('\n')

	case "text":
		lines := strings.Split(el.Text, "\n")
		fs := el.FontSize
		if fs < 12 {
			fs = 14
		}
		anchor := "start"
		tx := el.X
		ty := el.Y + fs
		if el.ContainerID != "" {
			if parent, ok := byID[el.ContainerID]; ok && parent.Type != "arrow" && parent.Type != "line" {
				anchor = "middle"
				tx = parent.X + parent.Width/2
				lineH := fs * 1.35
				totalH := float64(len(lines)) * lineH
				ty = parent.Y + (parent.Height-totalH)/2 + fs*0.88
			} else if el.TextAlign == "center" {
				anchor = "middle"
				tx = el.X + el.Width/2
				ty = el.Y + el.Height/2 + fs*0.35
			}
		} else if el.TextAlign == "center" {
			anchor = "middle"
			tx = el.X + el.Width/2
		}

		// Pill background for edge labels.
		if fill != "none" && el.ContainerID != "" {
			if parent, ok := byID[el.ContainerID]; ok && (parent.Type == "arrow" || parent.Type == "line") {
				fmt.Fprintf(b, `  <rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="4" fill="%s" stroke="#e2e8f0" stroke-width="1"/>`,
					el.X, el.Y, el.Width, el.Height, fill)
				b.WriteByte('\n')
			}
		}

		fmt.Fprintf(b, `  <text x="%.1f" y="%.1f" text-anchor="%s" font-family="%s" font-size="%.1f" fill="%s" opacity="%.2f">`,
			tx, ty, anchor, xmlEscape(SystemCJKFontStack), fs, stroke, opacity)
		lineH := fs * 1.35
		for i, ln := range lines {
			if i == 0 {
				fmt.Fprintf(b, `<tspan x="%.1f" dy="0">%s</tspan>`, tx, xmlEscape(ln))
			} else {
				fmt.Fprintf(b, `<tspan x="%.1f" dy="%.1f">%s</tspan>`, tx, lineH, xmlEscape(ln))
			}
		}
		b.WriteString("</text>\n")
	}
}

// ExportSpatialBoardSVG renders a `.fdbboard.json` spatial knowledge canvas into a safe vector SVG snapshot.
func ExportSpatialBoardSVG(board *SpatialBoard, opts SVGExportOptions) (string, SVGMetrics, error) {
	if board == nil {
		return "", SVGMetrics{}, errors.New("spatial board is nil")
	}
	pad := opts.Padding
	if pad <= 0 {
		pad = DefaultSVGPadding
	}

	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	hasItem := false

	expand := func(x, y, w, h float64) {
		hasItem = true
		if x < minX {
			minX = x
		}
		if y < minY {
			minY = y
		}
		if x+w > maxX {
			maxX = x + w
		}
		if y+h > maxY {
			maxY = y + h
		}
	}

	for _, f := range board.Frames {
		expand(f.X, f.Y, f.W, f.H)
	}
	nodeByID := make(map[string]SpatialNode, len(board.Nodes))
	for _, n := range board.Nodes {
		expand(n.X, n.Y, n.W, n.H)
		nodeByID[n.ID] = n
	}
	frameByID := make(map[string]SpatialFrame, len(board.Frames))
	for _, f := range board.Frames {
		frameByID[f.ID] = f
	}

	if !hasItem {
		minX, minY, maxX, maxY = 0, 0, 720, 400
	}

	vx := math.Floor(minX - pad)
	vy := math.Floor(minY - pad)
	vw := math.Ceil((maxX - minX) + pad*2)
	vh := math.Ceil((maxY - minY) + pad*2)
	if vw < 240 {
		vw = 240
	}
	if vh < 140 {
		vh = 140
	}
	bg := sanitizeSVGColor(opts.Background, "#fafafa")

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" viewBox="%.0f %.0f %.0f %.0f" role="img">`,
		vw, vh, vx, vy, vw, vh)
	b.WriteByte('\n')
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = strings.TrimSpace(board.Title)
	}
	if title == "" {
		title = "FDBase Spatial Knowledge Canvas"
	}
	fmt.Fprintf(&b, `  <title>%s</title>`, xmlEscape(title))
	b.WriteByte('\n')
	b.WriteString(`  <defs>
    <marker id="sp-arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
      <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="#475569"/>
    </marker>
  </defs>
`)
	fmt.Fprintf(&b, `  <rect x="%.0f" y="%.0f" width="%.0f" height="%.0f" fill="%s"/>`, vx, vy, vw, vh, bg)
	b.WriteByte('\n')

	// 1. Frames
	for _, f := range board.Frames {
		accent := spatialTokenColor(f.ColorToken)
		fmt.Fprintf(&b, `  <g>
    <rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="12" fill="#f4f4f5" fill-opacity="0.7" stroke="%s" stroke-width="1.5" stroke-dasharray="6 4"/>
    <text x="%.1f" y="%.1f" font-family="%s" font-size="13" font-weight="600" fill="#18181b">%s</text>
    <text x="%.1f" y="%.1f" text-anchor="end" font-family="%s" font-size="11" fill="#71717a">#frame:%s</text>
  </g>
`, f.X, f.Y, f.W, f.H, accent,
			f.X+14, f.Y+24, xmlEscape(SystemCJKFontStack), xmlEscape(f.Title),
			f.X+f.W-14, f.Y+24, xmlEscape(SystemCJKFontStack), xmlEscape(f.ID))
	}

	// 2. Edges (cubic Bezier curves)
	for _, e := range board.Edges {
		fx, fy, fw, fh, ok1 := resolveSpatialBox(e.From, nodeByID, frameByID)
		tx, ty, tw, th, ok2 := resolveSpatialBox(e.To, nodeByID, frameByID)
		if !ok1 || !ok2 {
			continue
		}
		sx, sy := fx+fw, fy+fh/2
		ex, ey := tx, ty+th/2
		if tx+tw < fx {
			sx, ex = fx, tx+tw
		}
		ctrl := math.Max(48, math.Abs(ex-sx)*0.45)
		c1x, c2x := sx+ctrl, ex-ctrl
		if ex < sx {
			c1x, c2x = sx-ctrl, ex+ctrl
		}
		dash := ""
		sw := 1.8
		switch e.Style {
		case "dashed":
			dash = ` stroke-dasharray="6 4"`
		case "thick":
			sw = 3.0
		}
		marker := ""
		if e.ArrowEnd {
			marker = ` marker-end="url(#sp-arrow)"`
		}
		fmt.Fprintf(&b, `  <path d="M %.1f %.1f C %.1f %.1f, %.1f %.1f, %.1f %.1f" fill="none" stroke="#475569" stroke-width="%.1f"%s%s/>`,
			sx, sy, c1x, sy, c2x, ey, ex, ey, sw, dash, marker)
		b.WriteByte('\n')
		if strings.TrimSpace(e.Label) != "" {
			mx, my := (sx+ex)/2, (sy+ey)/2
			fmt.Fprintf(&b, `  <rect x="%.1f" y="%.1f" width="84" height="20" rx="10" fill="#ffffff" stroke="#d4d4d8" stroke-width="1"/>
  <text x="%.1f" y="%.1f" text-anchor="middle" font-family="%s" font-size="11" fill="#52525b">%s</text>
`, mx-42, my-10, mx, my+4, xmlEscape(SystemCJKFontStack), xmlEscape(truncateRunes(e.Label, 14)))
		}
	}

	// 3. Nodes
	for _, n := range board.Nodes {
		badgeLabel, badgeStroke, badgeBg := spatialKindBadge(n.Kind)
		fmt.Fprintf(&b, `  <g>
    <rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="10" fill="#ffffff" stroke="#d4d4d8" stroke-width="1.2"/>
    <rect x="%.1f" y="%.1f" width="66" height="20" rx="5" fill="%s" stroke="%s" stroke-width="1"/>
    <text x="%.1f" y="%.1f" text-anchor="middle" font-family="%s" font-size="11" font-weight="600" fill="%s">%s</text>
    <text x="%.1f" y="%.1f" font-family="%s" font-size="14" font-weight="600" fill="#18181b">%s</text>
`, n.X, n.Y, n.W, n.H,
			n.X+12, n.Y+12, badgeBg, badgeStroke,
			n.X+45, n.Y+26, xmlEscape(SystemCJKFontStack), badgeStroke, xmlEscape(badgeLabel),
			n.X+86, n.Y+27, xmlEscape(SystemCJKFontStack), xmlEscape(truncateRunes(n.Title, 22)))

		if strings.TrimSpace(n.Content) != "" {
			fmt.Fprintf(&b, `    <text x="%.1f" y="%.1f" font-family="%s" font-size="12" fill="#52525b">%s</text>`,
				n.X+14, n.Y+56, xmlEscape(SystemCJKFontStack), xmlEscape(truncateRunes(n.Content, 34)))
			b.WriteByte('\n')
		}
		if strings.TrimSpace(n.TargetURI) != "" {
			fmt.Fprintf(&b, `    <text x="%.1f" y="%.1f" font-family="%s" font-size="11" fill="#2563eb">%s</text>`,
				n.X+14, n.Y+n.H-14, xmlEscape(SystemCJKFontStack), xmlEscape(truncateRunes(n.TargetURI, 42)))
			b.WriteByte('\n')
		}
		b.WriteString("  </g>\n")
	}

	b.WriteString("</svg>\n")
	svg := b.String()
	if err := ValidateSafeSVG(svg); err != nil {
		return "", SVGMetrics{}, err
	}
	return svg, SVGMetrics{
		Width:        int(vw),
		Height:       int(vh),
		ElementCount: len(board.Frames) + len(board.Nodes) + len(board.Edges),
	}, nil
}

func resolveSpatialBox(id string, nodes map[string]SpatialNode, frames map[string]SpatialFrame) (x, y, w, h float64, ok bool) {
	if n, exists := nodes[id]; exists {
		return n.X, n.Y, n.W, n.H, true
	}
	if f, exists := frames[id]; exists {
		return f.X, f.Y, f.W, f.H, true
	}
	return 0, 0, 0, 0, false
}

func spatialTokenColor(tok string) string {
	switch strings.ToLower(strings.TrimSpace(tok)) {
	case "accent":
		return "#2563eb"
	case "success":
		return "#16a34a"
	case "warning":
		return "#d97706"
	case "danger":
		return "#dc2626"
	default:
		return "#71717a"
	}
}

func spatialKindBadge(kind string) (label, stroke, bg string) {
	switch kind {
	case "doc_ref":
		return "DOC", "#2563eb", "#eff6ff"
	case "table_ref":
		return "TABLE", "#059669", "#ecfdf5"
	case "slide_ref":
		return "SLIDE", "#d97706", "#fffbeb"
	case "entity":
		return "ENTITY", "#7c3aed", "#f5f3ff"
	default:
		return "NOTE", "#52525b", "#f4f4f5"
	}
}

func truncateRunes(s string, max int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 1 {
		return string(runes[:max])
	}
	return string(runes[:max-1]) + "…"
}

// ValidateSafeSVG strictly verifies well-formed XML and zero XSS vectors (no script,
// foreignObject, iframe, object, embed, event handler attributes, or external/javascript URIs).
func ValidateSafeSVG(svg string) error {
	dec := xml.NewDecoder(strings.NewReader(svg))
	rootSeen := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid SVG XML: %w", err)
		}
		if se, ok := tok.(xml.StartElement); ok {
			tag := strings.ToLower(se.Name.Local)
			if !rootSeen {
				if tag != "svg" {
					return fmt.Errorf("SVG root element must be <svg>, got <%s>", se.Name.Local)
				}
				rootSeen = true
			}
			switch tag {
			case "script", "foreignobject", "iframe", "object", "embed", "animate", "set":
				return fmt.Errorf("forbidden SVG element <%s>", se.Name.Local)
			}
			for _, attr := range se.Attr {
				name := strings.ToLower(attr.Name.Local)
				val := strings.ToLower(strings.TrimSpace(attr.Value))
				if strings.HasPrefix(name, "on") && len(name) >= 4 {
					return fmt.Errorf("forbidden SVG event attribute %q", attr.Name.Local)
				}
				if strings.Contains(val, "javascript:") || strings.Contains(val, "vbscript:") || strings.Contains(val, "data:text/html") {
					return fmt.Errorf("forbidden URI scheme in attribute %q", attr.Name.Local)
				}
				if (name == "href" || name == "src") && (strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://")) {
					return fmt.Errorf("forbidden external URL in attribute %q", attr.Name.Local)
				}
			}
		}
	}
	if !rootSeen {
		return errors.New("empty SVG document")
	}
	return nil
}
