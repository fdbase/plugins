package main

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
)

// MermaidOptions configures Mermaid-to-Excalidraw conversion.
type MermaidOptions struct {
	Roughness int // 0 = crisp vector, 1 = hand-drawn Excalidraw feel
}

// MermaidStats summarizes the converted Mermaid diagram.
type MermaidStats struct {
	Direction     string `json:"direction"`
	NodeCount     int    `json:"node_count"`
	EdgeCount     int    `json:"edge_count"`
	SubgraphCount int    `json:"subgraph_count"`
	ElementCount  int    `json:"element_count"`
}

type mermaidNode struct {
	ID         string
	Label      string
	Shape      string // rectangle | round | diamond | ellipse
	SubgraphID string
	Order      int
	Layer      int
	X, Y, W, H float64
	ExID       string
}

type mermaidEdge struct {
	From  string
	To    string
	Label string
	Style string // solid | dashed | thick
	Arrow bool
}

type mermaidSubgraph struct {
	ID      string
	Title   string
	Parent  string
	Order   int
	Members []string
	ExID    string
}

type mermaidGraph struct {
	Direction string // TD | TB | LR | RL | BT
	Nodes     map[string]*mermaidNode
	NodeOrder []string
	Edges     []mermaidEdge
	Subgraphs map[string]*mermaidSubgraph
	SubOrder  []string
}

// MermaidToExcalidraw parses a Mermaid flowchart/graph diagram into an editable,
// auto-laid-out Excalidraw v2 document. Supports TD/TB/LR/RL/BT directions,
// node shapes ([rect], (round), {diamond}, ((circle))), edges (--> / -.-> / ==> / ---)
// with labels, chained edges, '&' multi-targets, and subgraph frames.
func MermaidToExcalidraw(source string, opts MermaidOptions) (*ExcalidrawDoc, *MermaidStats, error) {
	if strings.TrimSpace(source) == "" {
		return nil, nil, errors.New("mermaid source is empty")
	}
	roughness := opts.Roughness
	if roughness < 0 || roughness > 2 {
		roughness = 1
	}

	g, err := parseMermaidFlowchart(source)
	if err != nil {
		return nil, nil, err
	}
	if len(g.NodeOrder) == 0 {
		return nil, nil, errors.New("mermaid flowchart contains no nodes")
	}

	layoutMermaidGraph(g)
	doc := buildExcalidrawFromMermaid(g, roughness)
	NormalizeExcalidraw(doc)
	if err := ValidateExcalidraw(doc, HardMaxElements); err != nil {
		return nil, nil, fmt.Errorf("generated excalidraw invalid: %w", err)
	}

	stats := &MermaidStats{
		Direction:     g.Direction,
		NodeCount:     len(g.NodeOrder),
		EdgeCount:     len(g.Edges),
		SubgraphCount: len(g.SubOrder),
		ElementCount:  len(doc.Elements),
	}
	return doc, stats, nil
}

func parseMermaidFlowchart(source string) (*mermaidGraph, error) {
	g := &mermaidGraph{
		Direction: "TD",
		Nodes:     make(map[string]*mermaidNode),
		Subgraphs: make(map[string]*mermaidSubgraph),
	}

	lines := splitMermaidStatements(source)
	headerFound := false
	var subStack []string
	subSeq := 0

	for _, rawLine := range lines {
		line := strings.TrimSpace(stripMermaidComment(rawLine))
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)

		// Header: flowchart TD | graph LR
		if !headerFound && (strings.HasPrefix(lower, "flowchart") || strings.HasPrefix(lower, "graph")) {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				dir := strings.ToUpper(fields[1])
				switch dir {
				case "TD", "TB", "LR", "RL", "BT":
					g.Direction = dir
				}
			}
			headerFound = true
			continue
		}

		// Ignore styling/class directives gracefully.
		if strings.HasPrefix(lower, "classdef ") ||
			strings.HasPrefix(lower, "class ") ||
			strings.HasPrefix(lower, "style ") ||
			strings.HasPrefix(lower, "linkstyle ") ||
			strings.HasPrefix(lower, "click ") ||
			strings.HasPrefix(lower, "direction ") {
			if strings.HasPrefix(lower, "direction ") {
				fields := strings.Fields(line)
				if len(fields) >= 2 && len(subStack) == 0 {
					dir := strings.ToUpper(fields[1])
					switch dir {
					case "TD", "TB", "LR", "RL", "BT":
						g.Direction = dir
					}
				}
			}
			continue
		}

		// Subgraph start
		if strings.HasPrefix(lower, "subgraph ") || lower == "subgraph" {
			subSeq++
			rest := strings.TrimSpace(line[len("subgraph"):])
			subID, subTitle := parseSubgraphHeader(rest, subSeq)
			parent := ""
			if len(subStack) > 0 {
				parent = subStack[len(subStack)-1]
			}
			if _, exists := g.Subgraphs[subID]; !exists {
				g.Subgraphs[subID] = &mermaidSubgraph{
					ID:     subID,
					Title:  subTitle,
					Parent: parent,
					Order:  len(g.SubOrder),
				}
				g.SubOrder = append(g.SubOrder, subID)
			}
			subStack = append(subStack, subID)
			continue
		}

		// Subgraph end
		if lower == "end" {
			if len(subStack) > 0 {
				subStack = subStack[:len(subStack)-1]
			}
			continue
		}

		curSub := ""
		if len(subStack) > 0 {
			curSub = subStack[len(subStack)-1]
		}

		if err := parseMermaidEdgeOrNodeLine(g, line, curSub); err != nil {
			return nil, err
		}
	}

	if !headerFound && len(g.NodeOrder) == 0 {
		return nil, errors.New("invalid mermaid flowchart: missing 'flowchart' or 'graph' header")
	}
	return g, nil
}

func splitMermaidStatements(source string) []string {
	var out []string
	for _, rawLine := range strings.Split(strings.ReplaceAll(source, "\r\n", "\n"), "\n") {
		line := stripMermaidComment(rawLine)
		// Split on semicolons outside quotes/brackets.
		inQuote := false
		depth := 0
		start := 0
		for i := 0; i < len(line); i++ {
			c := line[i]
			if c == '"' {
				inQuote = !inQuote
				continue
			}
			if inQuote {
				continue
			}
			switch c {
			case '[', '(', '{':
				depth++
			case ']', ')', '}':
				if depth > 0 {
					depth--
				}
			case ';':
				if depth == 0 {
					out = append(out, line[start:i])
					start = i + 1
				}
			}
		}
		out = append(out, line[start:])
	}
	return out
}

func stripMermaidComment(line string) string {
	inQuote := false
	for i := 0; i < len(line)-1; i++ {
		if line[i] == '"' {
			inQuote = !inQuote
			continue
		}
		if !inQuote && line[i] == '%' && line[i+1] == '%' {
			return line[:i]
		}
	}
	return line
}

func parseSubgraphHeader(rest string, seq int) (id, title string) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		id = fmt.Sprintf("sg_%d", seq)
		return id, fmt.Sprintf("Group %d", seq)
	}
	// Format: ID["Title"] or ID [Title]
	if idx := strings.IndexByte(rest, '['); idx > 0 && strings.HasSuffix(rest, "]") {
		rawID := strings.TrimSpace(rest[:idx])
		rawTitle := strings.TrimSpace(rest[idx+1 : len(rest)-1])
		id = sanitizeMermaidID(rawID, fmt.Sprintf("sg_%d", seq))
		title = unquoteMermaidLabel(rawTitle)
		if title == "" {
			title = id
		}
		return id, title
	}
	// Format: "Title"
	if strings.HasPrefix(rest, "\"") && strings.HasSuffix(rest, "\"") && len(rest) >= 2 {
		title = unquoteMermaidLabel(rest)
		id = fmt.Sprintf("sg_%d", seq)
		return id, title
	}
	// Format: ID Title or just ID
	if sp := strings.IndexAny(rest, " \t"); sp > 0 {
		rawID := strings.TrimSpace(rest[:sp])
		rawTitle := strings.TrimSpace(rest[sp+1:])
		id = sanitizeMermaidID(rawID, fmt.Sprintf("sg_%d", seq))
		title = unquoteMermaidLabel(rawTitle)
		if title == "" {
			title = id
		}
		return id, title
	}
	id = sanitizeMermaidID(rest, fmt.Sprintf("sg_%d", seq))
	return id, rest
}

type edgeToken struct {
	Start int
	End   int
	Style string
	Arrow bool
	Label string
}

func parseMermaidEdgeOrNodeLine(g *mermaidGraph, line, curSub string) error {
	tokens := scanEdgeOperators(line)
	if len(tokens) == 0 {
		// Single node declaration (possibly with &).
		for _, part := range splitAmpersandTopLevel(line) {
			if _, ok := upsertMermaidNodeToken(g, part, curSub); !ok {
				continue
			}
		}
		return nil
	}

	// Build chain segments between edge operators: seg[0] op[0] seg[1] op[1] seg[2] ...
	segments := make([]string, 0, len(tokens)+1)
	cursor := 0
	for _, tok := range tokens {
		segments = append(segments, strings.TrimSpace(line[cursor:tok.Start]))
		cursor = tok.End
	}
	segments = append(segments, strings.TrimSpace(line[cursor:]))

	segNodeIDs := make([][]string, len(segments))
	for i, seg := range segments {
		for _, part := range splitAmpersandTopLevel(seg) {
			if id, ok := upsertMermaidNodeToken(g, part, curSub); ok {
				segNodeIDs[i] = append(segNodeIDs[i], id)
			}
		}
	}

	for i, tok := range tokens {
		froms := segNodeIDs[i]
		tos := segNodeIDs[i+1]
		for _, f := range froms {
			for _, t := range tos {
				g.Edges = append(g.Edges, mermaidEdge{
					From:  f,
					To:    t,
					Label: tok.Label,
					Style: tok.Style,
					Arrow: tok.Arrow,
				})
			}
		}
	}
	return nil
}

// scanEdgeOperators locates Mermaid edge operators outside quotes and shape brackets.
func scanEdgeOperators(line string) []edgeToken {
	var out []edgeToken
	inQuote := false
	bracketDepth := 0
	n := len(line)

	for i := 0; i < n; {
		c := line[i]
		if c == '"' {
			inQuote = !inQuote
			i++
			continue
		}
		if inQuote {
			i++
			continue
		}
		if c == '[' || c == '(' || c == '{' {
			bracketDepth++
			i++
			continue
		}
		if c == ']' || c == ')' || c == '}' {
			if bracketDepth > 0 {
				bracketDepth--
			}
			i++
			continue
		}
		if bracketDepth > 0 {
			i++
			continue
		}

		// Try inline-labeled edges first:
		// -- label -->   /   -. label .->   /   == label ==>
		if tok, ok := matchLabeledEdge(line, i); ok {
			out = append(out, tok)
			i = tok.End
			continue
		}

		// Standard operators: -.->, -.-, ==>, ===, -->, ---
		var style string
		var arrow bool
		var opLen int
		rest := line[i:]
		switch {
		case strings.HasPrefix(rest, "-.->"):
			style, arrow, opLen = "dashed", true, 4
		case strings.HasPrefix(rest, "-.-"):
			style, arrow, opLen = "dashed", false, 3
		case strings.HasPrefix(rest, "==>"):
			style, arrow, opLen = "thick", true, 3
		case strings.HasPrefix(rest, "==="):
			style, arrow, opLen = "thick", false, 3
		case strings.HasPrefix(rest, "-->"):
			style, arrow, opLen = "solid", true, 3
		case strings.HasPrefix(rest, "---"):
			style, arrow, opLen = "solid", false, 3
		}
		if opLen > 0 {
			end := i + opLen
			label := ""
			// Check pipe label: -->|label|
			j := end
			for j < n && (line[j] == ' ' || line[j] == '\t') {
				j++
			}
			if j < n && line[j] == '|' {
				if closePipe := strings.IndexByte(line[j+1:], '|'); closePipe >= 0 {
					label = unquoteMermaidLabel(strings.TrimSpace(line[j+1 : j+1+closePipe]))
					end = j + 1 + closePipe + 1
				}
			}
			out = append(out, edgeToken{
				Start: i,
				End:   end,
				Style: style,
				Arrow: arrow,
				Label: label,
			})
			i = end
			continue
		}
		i++
	}
	return out
}

func matchLabeledEdge(line string, start int) (edgeToken, bool) {
	rest := line[start:]
	type spec struct {
		open  string
		close string
		style string
		arrow bool
	}
	specs := []spec{
		{"-. ", " .->", "dashed", true},
		{"-.", ".->", "dashed", true},
		{"-. ", " .-", "dashed", false},
		{"== ", " ==>", "thick", true},
		{"== ", " ===", "thick", false},
		{"-- ", " -->", "solid", true},
		{"-- ", " ---", "solid", false},
	}
	for _, sp := range specs {
		if !strings.HasPrefix(rest, sp.open) {
			continue
		}
		afterOpen := rest[len(sp.open):]
		idx := strings.Index(afterOpen, sp.close)
		if idx <= 0 {
			continue
		}
		lbl := strings.TrimSpace(afterOpen[:idx])
		// Avoid matching across another node separator if empty or contains arrow chars.
		if lbl == "" || strings.Contains(lbl, "-->") || strings.Contains(lbl, "==>") {
			continue
		}
		return edgeToken{
			Start: start,
			End:   start + len(sp.open) + idx + len(sp.close),
			Style: sp.style,
			Arrow: sp.arrow,
			Label: unquoteMermaidLabel(lbl),
		}, true
	}
	return edgeToken{}, false
}

func splitAmpersandTopLevel(seg string) []string {
	var out []string
	inQuote := false
	depth := 0
	start := 0
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		switch c {
		case '[', '(', '{':
			depth++
		case ']', ')', '}':
			if depth > 0 {
				depth--
			}
		case '&':
			if depth == 0 {
				out = append(out, strings.TrimSpace(seg[start:i]))
				start = i + 1
			}
		}
	}
	out = append(out, strings.TrimSpace(seg[start:]))
	return out
}

func upsertMermaidNodeToken(g *mermaidGraph, raw string, curSub string) (string, bool) {
	tok := strings.TrimSpace(raw)
	if tok == "" {
		return "", false
	}
	// Strip :::className suffix if present.
	if idx := strings.Index(tok, ":::"); idx > 0 {
		tok = strings.TrimSpace(tok[:idx])
	}

	id, label, shape, hasExplicit := parseMermaidNodeExpr(tok)
	if id == "" {
		return "", false
	}

	node, exists := g.Nodes[id]
	if !exists {
		if label == "" {
			label = id
		}
		if shape == "" {
			shape = "rectangle"
		}
		node = &mermaidNode{
			ID:         id,
			Label:      label,
			Shape:      shape,
			SubgraphID: curSub,
			Order:      len(g.NodeOrder),
		}
		g.Nodes[id] = node
		g.NodeOrder = append(g.NodeOrder, id)
	} else {
		if hasExplicit && label != "" {
			node.Label = label
			node.Shape = shape
		}
		if node.SubgraphID == "" && curSub != "" {
			node.SubgraphID = curSub
		}
	}

	if curSub != "" {
		if sg, ok := g.Subgraphs[curSub]; ok {
			found := false
			for _, m := range sg.Members {
				if m == id {
					found = true
					break
				}
			}
			if !found {
				sg.Members = append(sg.Members, id)
			}
		}
	}
	return id, true
}

func parseMermaidNodeExpr(tok string) (id, label, shape string, hasExplicit bool) {
	// Find first shape delimiter: [, (, {, >
	delimIdx := strings.IndexAny(tok, "[({>")
	if delimIdx < 0 {
		cleanID := sanitizeMermaidID(tok, "")
		return cleanID, cleanID, "rectangle", false
	}
	rawID := strings.TrimSpace(tok[:delimIdx])
	if rawID == "" {
		return "", "", "", false
	}
	id = sanitizeMermaidID(rawID, "")
	if id == "" {
		return "", "", "", false
	}
	tail := strings.TrimSpace(tok[delimIdx:])

	type delimPair struct {
		open  string
		close string
		shape string
	}
	pairs := []delimPair{
		{"(((", ")))", "ellipse"},
		{"((", "))", "ellipse"},
		{"([", "])", "round"},
		{"[(", ")]", "round"},
		{"[[", "]]", "rectangle"},
		{"{{", "}}", "diamond"},
		{"[", "]", "rectangle"},
		{"(", ")", "round"},
		{"{", "}", "diamond"},
		{">", "]", "rectangle"},
	}
	for _, p := range pairs {
		if strings.HasPrefix(tail, p.open) && strings.HasSuffix(tail, p.close) && len(tail) >= len(p.open)+len(p.close) {
			inner := strings.TrimSpace(tail[len(p.open) : len(tail)-len(p.close)])
			return id, unquoteMermaidLabel(inner), p.shape, true
		}
	}
	return id, id, "rectangle", false
}

func unquoteMermaidLabel(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = s[1 : len(s)-1]
	}
	replacer := strings.NewReplacer(
		"<br/>", "\n",
		"<br />", "\n",
		"<br>", "\n",
		"<BR/>", "\n",
		"<BR>", "\n",
		"\\n", "\n",
	)
	return strings.TrimSpace(replacer.Replace(s))
}

func sanitizeMermaidID(raw, fallback string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	res := b.String()
	if res == "" {
		return fallback
	}
	if len(res) > 48 {
		res = res[:48]
	}
	return res
}

func measureMermaidLabel(label string, shape string) (w, h float64) {
	lines := strings.Split(label, "\n")
	maxUnits := 0.0
	for _, ln := range lines {
		units := 0.0
		for _, r := range ln {
			if r > 0x7F {
				units += 1.85 // CJK wide rune
			} else {
				units += 1.0
			}
		}
		if units > maxUnits {
			maxUnits = units
		}
	}
	w = math.Max(120, math.Min(300, maxUnits*9.5+44))
	h = math.Max(52, float64(len(lines))*24+28)
	switch shape {
	case "diamond":
		w = math.Max(136, w*1.22)
		h = math.Max(84, h*1.32)
	case "ellipse":
		w = math.Max(120, w*1.12)
		h = math.Max(68, h*1.18)
	}
	return math.Round(w), math.Round(h)
}

// layoutMermaidGraph assigns deterministic layered coordinates (Sugiyama-style).
func layoutMermaidGraph(g *mermaidGraph) {
	// 1. Measure node sizes.
	for _, id := range g.NodeOrder {
		n := g.Nodes[id]
		n.W, n.H = measureMermaidLabel(n.Label, n.Shape)
	}

	// 2. Build adjacency & break cycles via deterministic DFS so layering always terminates.
	adj := make(map[string][]string, len(g.NodeOrder))
	inDeg := make(map[string]int, len(g.NodeOrder))
	for _, id := range g.NodeOrder {
		inDeg[id] = 0
	}
	state := make(map[string]int, len(g.NodeOrder)) // 0=unvisited, 1=visiting, 2=done
	acyclicEdges := make([]mermaidEdge, 0, len(g.Edges))

	// Build raw adjacency first.
	rawAdj := make(map[string][]mermaidEdge, len(g.NodeOrder))
	for _, e := range g.Edges {
		if e.From == e.To {
			continue
		}
		rawAdj[e.From] = append(rawAdj[e.From], e)
	}
	var dfs func(u string)
	dfs = func(u string) {
		state[u] = 1
		for _, e := range rawAdj[u] {
			if state[e.To] == 1 {
				// Back-edge in cycle: skip for layering rank calculation.
				continue
			}
			acyclicEdges = append(acyclicEdges, e)
			if state[e.To] == 0 {
				dfs(e.To)
			}
		}
		state[u] = 2
	}
	for _, id := range g.NodeOrder {
		if state[id] == 0 {
			dfs(id)
		}
	}

	for _, e := range acyclicEdges {
		adj[e.From] = append(adj[e.From], e.To)
		inDeg[e.To]++
	}

	// 3. Longest-path topological layering.
	queue := make([]string, 0, len(g.NodeOrder))
	for _, id := range g.NodeOrder {
		if inDeg[id] == 0 {
			queue = append(queue, id)
		}
	}
	if len(queue) == 0 && len(g.NodeOrder) > 0 {
		queue = append(queue, g.NodeOrder[0])
	}
	visited := make(map[string]bool, len(g.NodeOrder))
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		visited[u] = true
		uLayer := g.Nodes[u].Layer
		for _, v := range adj[u] {
			if g.Nodes[v].Layer < uLayer+1 {
				g.Nodes[v].Layer = uLayer + 1
			}
			inDeg[v]--
			if inDeg[v] <= 0 {
				queue = append(queue, v)
			}
		}
	}

	// Group nodes into layers.
	maxLayer := 0
	for _, id := range g.NodeOrder {
		if g.Nodes[id].Layer > maxLayer {
			maxLayer = g.Nodes[id].Layer
		}
	}
	layers := make([][]*mermaidNode, maxLayer+1)
	for _, id := range g.NodeOrder {
		n := g.Nodes[id]
		layers[n.Layer] = append(layers[n.Layer], n)
	}

	// Sort each layer by subgraph grouping first, then declaration order for clean frame boxes.
	subRank := make(map[string]int, len(g.SubOrder))
	for i, sid := range g.SubOrder {
		subRank[sid] = i + 1
	}
	for l := range layers {
		sort.SliceStable(layers[l], func(i, j int) bool {
			si, sj := subRank[layers[l][i].SubgraphID], subRank[layers[l][j].SubgraphID]
			if si != sj {
				return si < sj
			}
			return layers[l][i].Order < layers[l][j].Order
		})
	}

	// 4. Compute coordinates based on direction.
	isHorizontal := g.Direction == "LR" || g.Direction == "RL"
	isReversed := g.Direction == "RL" || g.Direction == "BT"

	const (
		marginX = 80.0
		marginY = 80.0
		gapMain = 96.0
		gapCross = 56.0
	)

	// Measure max dimension per layer along main axis and total span along cross axis.
	layerDepth := make([]float64, len(layers))
	layerCross := make([]float64, len(layers))
	maxCross := 0.0
	for l, nodes := range layers {
		for idx, n := range nodes {
			if isHorizontal {
				if n.W > layerDepth[l] {
					layerDepth[l] = n.W
				}
				layerCross[l] += n.H
			} else {
				if n.H > layerDepth[l] {
					layerDepth[l] = n.H
				}
				layerCross[l] += n.W
			}
			if idx > 0 {
				layerCross[l] += gapCross
			}
		}
		if layerCross[l] > maxCross {
			maxCross = layerCross[l]
		}
	}

	// Place layers sequentially along main axis.
	mainCursor := marginY
	if isHorizontal {
		mainCursor = marginX
	}
	orderLayers := make([]int, len(layers))
	for l := range layers {
		if isReversed {
			orderLayers[l] = len(layers) - 1 - l
		} else {
			orderLayers[l] = l
		}
	}

	for _, l := range orderLayers {
		nodes := layers[l]
		if len(nodes) == 0 {
			continue
		}
		crossOffset := marginX + (maxCross-layerCross[l])/2
		if isHorizontal {
			crossOffset = marginY + (maxCross-layerCross[l])/2
		}
		for _, n := range nodes {
			if isHorizontal {
				n.X = math.Round(mainCursor + (layerDepth[l]-n.W)/2)
				n.Y = math.Round(crossOffset)
				crossOffset += n.H + gapCross
			} else {
				n.X = math.Round(crossOffset)
				n.Y = math.Round(mainCursor + (layerDepth[l]-n.H)/2)
				crossOffset += n.W + gapCross
			}
		}
		mainCursor += layerDepth[l] + gapMain
	}
}

func buildExcalidrawFromMermaid(g *mermaidGraph, roughness int) *ExcalidrawDoc {
	doc := &ExcalidrawDoc{
		Type:     ExcalidrawType,
		Version:  ExcalidrawVersion,
		Source:   ExcalidrawSource,
		Elements: make([]ExcalidrawElement, 0, len(g.SubOrder)+len(g.NodeOrder)*2+len(g.Edges)*2),
		AppState: map[string]any{
			"viewBackgroundColor": "#ffffff",
			"gridSize":            20,
		},
	}

	// Deterministic IDs & seeds.
	for _, sid := range g.SubOrder {
		g.Subgraphs[sid].ExID = "frm_" + sid
	}
	for _, nid := range g.NodeOrder {
		g.Nodes[nid].ExID = "node_" + nid
	}

	// 1. Subgraph frames first (so they render behind nodes).
	const framePad = 28.0
	const frameTopPad = 42.0
	for _, sid := range g.SubOrder {
		sg := g.Subgraphs[sid]
		minX, minY := math.Inf(1), math.Inf(1)
		maxX, maxY := math.Inf(-1), math.Inf(-1)
		hasNode := false
		for _, nid := range g.NodeOrder {
			n := g.Nodes[nid]
			if nodeInSubgraph(g, n, sid) {
				hasNode = true
				if n.X < minX {
					minX = n.X
				}
				if n.Y < minY {
					minY = n.Y
				}
				if n.X+n.W > maxX {
					maxX = n.X + n.W
				}
				if n.Y+n.H > maxY {
					maxY = n.Y + n.H
				}
			}
		}
		if !hasNode {
			continue
		}
		doc.Elements = append(doc.Elements, ExcalidrawElement{
			ID:              sg.ExID,
			Type:            "frame",
			Name:            sg.Title,
			X:               math.Round(minX - framePad),
			Y:               math.Round(minY - frameTopPad),
			Width:           math.Round((maxX - minX) + framePad*2),
			Height:          math.Round((maxY - minY) + frameTopPad + framePad),
			StrokeColor:     "#64748b",
			BackgroundColor: "transparent",
			StrokeWidth:     1.5,
			StrokeStyle:     "dashed",
			Roughness:       0,
			Opacity:         100,
			Version:         1,
			Seed:            stableSeed(sg.ExID),
		})
	}

	// Precompute bound arrow elements for each node.
	boundArrows := make(map[string][]ExcalidrawBoundElement, len(g.NodeOrder))
	edgeIDs := make([]string, len(g.Edges))
	for i, e := range g.Edges {
		eid := fmt.Sprintf("edge_%d_%s_%s", i+1, e.From, e.To)
		if len(eid) > 60 {
			eid = fmt.Sprintf("edge_%d", i+1)
		}
		edgeIDs[i] = eid
		elType := "line"
		if e.Arrow {
			elType = "arrow"
		}
		boundArrows[e.From] = append(boundArrows[e.From], ExcalidrawBoundElement{ID: eid, Type: elType})
		boundArrows[e.To] = append(boundArrows[e.To], ExcalidrawBoundElement{ID: eid, Type: elType})
	}

	// 2. Node shapes + bound label texts.
	for _, nid := range g.NodeOrder {
		n := g.Nodes[nid]
		textID := "txt_" + nid
		exType := "rectangle"
		var roundness *ExcalidrawRoundness
		bg := "#f8fafc"
		stroke := "#1e293b"

		switch n.Shape {
		case "round":
			exType = "rectangle"
			roundness = &ExcalidrawRoundness{Type: 3}
			bg = "#eff6ff"
			stroke = "#1d4ed8"
		case "diamond":
			exType = "diamond"
			bg = "#fef3c7"
			stroke = "#b45309"
		case "ellipse":
			exType = "ellipse"
			bg = "#ecfdf5"
			stroke = "#047857"
		default:
			exType = "rectangle"
		}

		frameID := ""
		if n.SubgraphID != "" {
			if sg, ok := g.Subgraphs[n.SubgraphID]; ok {
				frameID = sg.ExID
			}
		}

		bounds := append([]ExcalidrawBoundElement{{ID: textID, Type: "text"}}, boundArrows[nid]...)
		doc.Elements = append(doc.Elements, ExcalidrawElement{
			ID:              n.ExID,
			Type:            exType,
			X:               n.X,
			Y:               n.Y,
			Width:           n.W,
			Height:          n.H,
			StrokeColor:     stroke,
			BackgroundColor: bg,
			FillStyle:       "solid",
			StrokeWidth:     2,
			StrokeStyle:     "solid",
			Roughness:       roughness,
			Opacity:         100,
			Roundness:       roundness,
			FrameID:         frameID,
			BoundElements:   bounds,
			Version:         1,
			Seed:            stableSeed(n.ExID),
		})

		doc.Elements = append(doc.Elements, ExcalidrawElement{
			ID:              textID,
			Type:            "text",
			X:               math.Round(n.X + 10),
			Y:               math.Round(n.Y + n.H/2 - 10),
			Width:           math.Round(n.W - 20),
			Height:          24,
			StrokeColor:     "#0f172a",
			BackgroundColor: "transparent",
			Text:            n.Label,
			OriginalText:    n.Label,
			FontSize:        15,
			FontFamily:      2,
			TextAlign:       "center",
			VerticalAlign:   "middle",
			ContainerID:     n.ExID,
			FrameID:         frameID,
			Roughness:       0,
			Opacity:         100,
			Version:         1,
			Seed:            stableSeed(textID),
		})
	}

	// 3. Edges (arrows/lines) + optional edge label text.
	for i, e := range g.Edges {
		fromNode := g.Nodes[e.From]
		toNode := g.Nodes[e.To]
		if fromNode == nil || toNode == nil {
			continue
		}
		sx, sy, ex, ey := computeEdgePorts(fromNode, toNode, g.Direction)
		dx := ex - sx
		dy := ey - sy

		elType := "line"
		endHead := ""
		if e.Arrow {
			elType = "arrow"
			endHead = "arrow"
		}
		strokeStyle := "solid"
		strokeWidth := 2.0
		switch e.Style {
		case "dashed":
			strokeStyle = "dashed"
		case "thick":
			strokeWidth = 3.5
		}

		eid := edgeIDs[i]
		var edgeBounds []ExcalidrawBoundElement
		labelID := ""
		if strings.TrimSpace(e.Label) != "" {
			labelID = fmt.Sprintf("elbl_%d", i+1)
			edgeBounds = []ExcalidrawBoundElement{{ID: labelID, Type: "text"}}
		}

		doc.Elements = append(doc.Elements, ExcalidrawElement{
			ID:              eid,
			Type:            elType,
			X:               math.Round(sx),
			Y:               math.Round(sy),
			Width:           math.Round(math.Abs(dx)),
			Height:          math.Round(math.Abs(dy)),
			StrokeColor:     "#334155",
			BackgroundColor: "transparent",
			StrokeWidth:     strokeWidth,
			StrokeStyle:     strokeStyle,
			Roughness:       roughness,
			Opacity:         100,
			Points:          [][2]float64{{0, 0}, {math.Round(dx), math.Round(dy)}},
			StartBinding:    &ExcalidrawBinding{ElementID: fromNode.ExID, Focus: 0, Gap: 4},
			EndBinding:      &ExcalidrawBinding{ElementID: toNode.ExID, Focus: 0, Gap: 4},
			EndArrowhead:    endHead,
			BoundElements:   edgeBounds,
			Version:         1,
			Seed:            stableSeed(eid),
		})

		if labelID != "" {
			lw, lh := measureMermaidLabel(e.Label, "rectangle")
			lw = math.Min(lw, 180)
			lh = math.Max(22, lh-16)
			mx := sx + dx/2 - lw/2
			my := sy + dy/2 - lh/2
			doc.Elements = append(doc.Elements, ExcalidrawElement{
				ID:              labelID,
				Type:            "text",
				X:               math.Round(mx),
				Y:               math.Round(my),
				Width:           math.Round(lw),
				Height:          math.Round(lh),
				StrokeColor:     "#475569",
				BackgroundColor: "#ffffff",
				Text:            e.Label,
				OriginalText:    e.Label,
				FontSize:        13,
				FontFamily:      2,
				TextAlign:       "center",
				VerticalAlign:   "middle",
				ContainerID:     eid,
				Roughness:       0,
				Opacity:         100,
				Version:         1,
				Seed:            stableSeed(labelID),
			})
		}
	}

	return doc
}

func nodeInSubgraph(g *mermaidGraph, n *mermaidNode, targetSubID string) bool {
	cur := n.SubgraphID
	for depth := 0; cur != "" && depth < 16; depth++ {
		if cur == targetSubID {
			return true
		}
		sg, ok := g.Subgraphs[cur]
		if !ok {
			break
		}
		cur = sg.Parent
	}
	return false
}

func computeEdgePorts(from, to *mermaidNode, direction string) (sx, sy, ex, ey float64) {
	fcx, fcy := from.X+from.W/2, from.Y+from.H/2
	tcx, tcy := to.X+to.W/2, to.Y+to.H/2

	isHorizontal := direction == "LR" || direction == "RL"
	if isHorizontal {
		if tcx >= fcx {
			return from.X + from.W, fcy, to.X, tcy
		}
		return from.X, fcy, to.X + to.W, tcy
	}
	if tcy >= fcy {
		return fcx, from.Y + from.H, tcx, to.Y
	}
	return fcx, from.Y, tcx, to.Y + to.H
}

func stableSeed(key string) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	v := int64(h.Sum32())
	if v == 0 {
		return 1
	}
	return v
}

// utf8WidthHelper avoids unused import when needed.
var _ = utf8.RuneCountInString
