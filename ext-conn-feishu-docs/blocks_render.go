package main

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	feishuBlocksPageSize  = 500
	maxFeishuBlockPages   = 20
	maxFeishuBlocksPerDoc = 10000
	maxFeishuTreeDepth    = 16
)

const (
	feishuBlockPage           = 1
	feishuBlockText           = 2
	feishuBlockHeading1       = 3
	feishuBlockHeading2       = 4
	feishuBlockHeading3       = 5
	feishuBlockHeading4       = 6
	feishuBlockHeading5       = 7
	feishuBlockHeading6       = 8
	feishuBlockHeading7       = 9
	feishuBlockHeading8       = 10
	feishuBlockHeading9       = 11
	feishuBlockBullet         = 12
	feishuBlockOrdered        = 13
	feishuBlockCode           = 14
	feishuBlockQuote          = 15
	feishuBlockEquation       = 16
	feishuBlockTodo           = 17
	feishuBlockBitable        = 18
	feishuBlockCallout        = 19
	feishuBlockDivider        = 22
	feishuBlockFile           = 23
	feishuBlockGrid           = 24
	feishuBlockGridColumn     = 25
	feishuBlockImage          = 27
	feishuBlockSheet          = 30
	feishuBlockTable          = 31
	feishuBlockTableCell      = 32
	feishuBlockQuoteContainer = 34
	feishuBlockToggle         = 42
	feishuBlockBoard          = 43
	feishuBlockFold           = 48
)

type feishuDocBlock struct {
	BlockID   string   `json:"block_id"`
	ParentID  string   `json:"parent_id"`
	Children  []string `json:"children"`
	BlockType int      `json:"block_type"`

	Page           *feishuTextBlock      `json:"page,omitempty"`
	Text           *feishuTextBlock      `json:"text,omitempty"`
	Heading1       *feishuTextBlock      `json:"heading1,omitempty"`
	Heading2       *feishuTextBlock      `json:"heading2,omitempty"`
	Heading3       *feishuTextBlock      `json:"heading3,omitempty"`
	Heading4       *feishuTextBlock      `json:"heading4,omitempty"`
	Heading5       *feishuTextBlock      `json:"heading5,omitempty"`
	Heading6       *feishuTextBlock      `json:"heading6,omitempty"`
	Heading7       *feishuTextBlock      `json:"heading7,omitempty"`
	Heading8       *feishuTextBlock      `json:"heading8,omitempty"`
	Heading9       *feishuTextBlock      `json:"heading9,omitempty"`
	Bullet         *feishuTextBlock      `json:"bullet,omitempty"`
	Ordered        *feishuTextBlock      `json:"ordered,omitempty"`
	Code           *feishuTextBlock      `json:"code,omitempty"`
	Quote          *feishuTextBlock      `json:"quote,omitempty"`
	Equation       *feishuTextBlock      `json:"equation,omitempty"`
	Todo           *feishuTextBlock      `json:"todo,omitempty"`
	Toggle         *feishuTextBlock      `json:"toggle,omitempty"`
	Fold           *feishuTextBlock      `json:"fold,omitempty"`
	Callout        *feishuCalloutBlock   `json:"callout,omitempty"`
	Grid           *feishuGridBlock      `json:"grid,omitempty"`
	GridColumn     *feishuGridColBlock   `json:"grid_column,omitempty"`
	Image          *feishuImageBlock     `json:"image,omitempty"`
	File           *feishuFileBlock      `json:"file,omitempty"`
	Table          *feishuTableBlock     `json:"table,omitempty"`
	Bitable        *feishuTokenRefBlock  `json:"bitable,omitempty"`
	Sheet          *feishuTokenRefBlock  `json:"sheet,omitempty"`
	Board          *feishuTokenRefBlock  `json:"board,omitempty"`
	QuoteContainer *struct{}             `json:"quote_container,omitempty"`
}

type feishuTextBlock struct {
	Style    *feishuBlockStyle   `json:"style,omitempty"`
	Elements []feishuTextElement `json:"elements,omitempty"`
}

type feishuBlockStyle struct {
	Align        int    `json:"align,omitempty"`
	Done         bool   `json:"done,omitempty"`
	Folded       bool   `json:"folded,omitempty"`
	Language     int    `json:"language,omitempty"`
	LanguageName string `json:"language_name,omitempty"`
	Wrap         bool   `json:"wrap,omitempty"`
	Sequence     string `json:"sequence,omitempty"`
}

type feishuTextElement struct {
	TextRun     *feishuTextRun     `json:"text_run,omitempty"`
	Equation    *feishuEquationEl  `json:"equation,omitempty"`
	MentionUser *feishuMentionUser `json:"mention_user,omitempty"`
	MentionDoc  *feishuMentionDoc  `json:"mention_doc,omitempty"`
	File        *feishuInlineFile  `json:"file,omitempty"`
}

type feishuTextRun struct {
	Content          string                  `json:"content"`
	TextElementStyle *feishuTextElementStyle `json:"text_element_style,omitempty"`
}

type feishuTextElementStyle struct {
	Bold          bool            `json:"bold,omitempty"`
	Italic        bool            `json:"italic,omitempty"`
	Strikethrough bool            `json:"strikethrough,omitempty"`
	Underline     bool            `json:"underline,omitempty"`
	InlineCode    bool            `json:"inline_code,omitempty"`
	Link          *feishuLinkAttr `json:"link,omitempty"`
}

type feishuLinkAttr struct {
	URL string `json:"url"`
}

type feishuEquationEl struct {
	Content string `json:"content"`
}

type feishuMentionUser struct {
	UserID string `json:"user_id"`
	Name   string `json:"name,omitempty"`
}

type feishuMentionDoc struct {
	Token   string `json:"token"`
	ObjType int    `json:"obj_type,omitempty"`
	URL     string `json:"url,omitempty"`
	Title   string `json:"title,omitempty"`
}

type feishuInlineFile struct {
	FileToken string `json:"file_token"`
}

type feishuCalloutBlock struct {
	BackgroundColor int    `json:"background_color,omitempty"`
	BorderColor     int    `json:"border_color,omitempty"`
	TextColor       int    `json:"text_color,omitempty"`
	EmojiID         string `json:"emoji_id,omitempty"`
}

type feishuGridBlock struct {
	ColumnSize int `json:"column_size,omitempty"`
}

type feishuGridColBlock struct {
	WidthRatio int `json:"width_ratio,omitempty"`
}

type feishuImageBlock struct {
	Width   int    `json:"width,omitempty"`
	Height  int    `json:"height,omitempty"`
	Token   string `json:"token"`
	Name    string `json:"name,omitempty"`
	Caption *struct {
		Content string `json:"content"`
	} `json:"caption,omitempty"`
}

type feishuFileBlock struct {
	Token    string `json:"token"`
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Size     int64  `json:"size,omitempty"`
}

type feishuTableBlock struct {
	Cells    []string            `json:"cells,omitempty"`
	Property feishuTableProperty `json:"property"`
}

type feishuTableProperty struct {
	RowSize      int   `json:"row_size"`
	ColumnSize   int   `json:"column_size"`
	HeaderRow    *bool `json:"header_row,omitempty"`
	HeaderColumn *bool `json:"header_column,omitempty"`
}

type feishuTokenRefBlock struct {
	Token string `json:"token"`
	Title string `json:"title,omitempty"`
}

// feishuAssetMeta captures safe metadata for images and files discovered inside DocX blocks.
type feishuAssetMeta struct {
	Kind        string `json:"kind"` // "image" | "file"
	Token       string `json:"token"`
	Name        string `json:"name"`
	MimeType    string `json:"mime_type,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	StreamURL   string `json:"stream_url,omitempty"`
	Placeholder string `json:"placeholder"`
}

type feishuRenderResult struct {
	Markdown    string
	Assets      []feishuAssetMeta
	Attachments []extsdk.ConnectorAttachmentRef
	BlockCount  int
	Truncated   bool
	Fallback    string
}

type feishuTreeRenderer struct {
	byID            map[string]*feishuDocBlock
	childrenMap     map[string][]string
	visited         map[string]bool
	spaceSlug       string
	baseURL         string
	allowCustomBase bool
	egressDomains   []string
	assets          []feishuAssetMeta
	attachments     []extsdk.ConnectorAttachmentRef
	seenAttURL      map[string]struct{}
}

func renderFeishuBlocks(
	blocks []feishuDocBlock,
	spaceSlug, baseURL string,
	allowCustomBase bool,
	egressDomains []string,
) feishuRenderResult {
	if len(blocks) == 0 {
		return feishuRenderResult{}
	}

	r := &feishuTreeRenderer{
		byID:            make(map[string]*feishuDocBlock, len(blocks)),
		childrenMap:     make(map[string][]string, len(blocks)),
		visited:         make(map[string]bool, len(blocks)),
		spaceSlug:       sanitizeFdbSpaceSlug(spaceSlug),
		baseURL:         baseURL,
		allowCustomBase: allowCustomBase,
		egressDomains:   egressDomains,
		seenAttURL:      make(map[string]struct{}),
	}

	order := make([]string, 0, len(blocks))
	for i := range blocks {
		blk := &blocks[i]
		id := strings.TrimSpace(blk.BlockID)
		if id == "" {
			id = fmt.Sprintf("_anon_%d", i)
			blk.BlockID = id
		}
		if _, dup := r.byID[id]; !dup {
			r.byID[id] = blk
			order = append(order, id)
		}
	}

	// Build effective child lists: start with explicit children[], then append any
	// block whose parent_id points to this parent and isn't already listed.
	childSeen := make(map[string]map[string]struct{}, len(blocks))
	for _, id := range order {
		blk := r.byID[id]
		if len(blk.Children) > 0 {
			seen := make(map[string]struct{}, len(blk.Children))
			list := make([]string, 0, len(blk.Children))
			for _, cid := range blk.Children {
				cid = strings.TrimSpace(cid)
				if cid == "" || cid == id {
					continue
				}
				if _, ok := seen[cid]; ok {
					continue
				}
				seen[cid] = struct{}{}
				list = append(list, cid)
			}
			r.childrenMap[id] = list
			childSeen[id] = seen
		}
	}
	for _, id := range order {
		blk := r.byID[id]
		pid := strings.TrimSpace(blk.ParentID)
		if pid == "" || pid == id {
			continue
		}
		if _, parentExists := r.byID[pid]; !parentExists {
			continue
		}
		seen := childSeen[pid]
		if seen == nil {
			seen = make(map[string]struct{})
			childSeen[pid] = seen
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			r.childrenMap[pid] = append(r.childrenMap[pid], id)
		}
	}

	// Identify root nodes: prefer Page blocks; otherwise nodes whose parent_id is absent from byID.
	roots := make([]string, 0, 2)
	for _, id := range order {
		if r.byID[id].BlockType == feishuBlockPage {
			roots = append(roots, id)
		}
	}
	if len(roots) == 0 {
		for _, id := range order {
			pid := strings.TrimSpace(r.byID[id].ParentID)
			if pid == "" {
				roots = append(roots, id)
			} else if _, exists := r.byID[pid]; !exists {
				roots = append(roots, id)
			}
		}
	}
	if len(roots) == 0 && len(order) > 0 {
		roots = append(roots, order[0])
	}

	md := r.renderSequence(roots, 0, 0)
	return feishuRenderResult{
		Markdown:    strings.TrimSpace(md),
		Assets:      r.assets,
		Attachments: r.attachments,
		BlockCount:  len(r.byID),
	}
}

func (r *feishuTreeRenderer) renderSequence(ids []string, treeDepth, listDepth int) string {
	if treeDepth >= maxFeishuTreeDepth || len(ids) == 0 {
		return ""
	}
	var parts []string
	orderedNum := 0
	var listRun []string
	lastListKind := 0

	flushList := func() {
		if len(listRun) > 0 {
			parts = append(parts, strings.Join(listRun, "\n"))
			listRun = nil
			lastListKind = 0
		}
	}

	for _, id := range ids {
		blk, ok := r.byID[id]
		if !ok || r.visited[id] {
			continue
		}
		if blk.BlockType == feishuBlockOrdered {
			orderedNum++
		} else {
			orderedNum = 0
		}

		isList := blk.BlockType == feishuBlockBullet || blk.BlockType == feishuBlockOrdered || blk.BlockType == feishuBlockTodo
		rendered := r.renderBlock(blk, treeDepth, listDepth, orderedNum)
		if rendered == "" {
			continue
		}
		if isList {
			if lastListKind != 0 && lastListKind != blk.BlockType {
				flushList()
			}
			lastListKind = blk.BlockType
			listRun = append(listRun, rendered)
		} else {
			flushList()
			parts = append(parts, rendered)
		}
	}
	flushList()
	return strings.Join(parts, "\n\n")
}

func (r *feishuTreeRenderer) renderBlock(blk *feishuDocBlock, treeDepth, listDepth, orderedNum int) string {
	if blk == nil || treeDepth >= maxFeishuTreeDepth || r.visited[blk.BlockID] {
		return ""
	}
	r.visited[blk.BlockID] = true
	children := r.childrenMap[blk.BlockID]

	switch blk.BlockType {
	case feishuBlockPage:
		var segs []string
		if blk.Page != nil {
			title := strings.TrimSpace(renderFeishuElements(blk.Page.Elements))
			if title != "" {
				segs = append(segs, "# "+title)
			}
		}
		if body := r.renderSequence(children, treeDepth+1, 0); body != "" {
			segs = append(segs, body)
		}
		return strings.Join(segs, "\n\n")

	case feishuBlockHeading1, feishuBlockHeading2, feishuBlockHeading3,
		feishuBlockHeading4, feishuBlockHeading5, feishuBlockHeading6,
		feishuBlockHeading7, feishuBlockHeading8, feishuBlockHeading9:
		tb, level := blk.headingPayload()
		text := ""
		folded := false
		if tb != nil {
			text = strings.TrimSpace(renderFeishuElements(tb.Elements))
			if tb.Style != nil {
				folded = tb.Style.Folded
			}
		}
		if folded {
			summary := escapeDirectiveAttr(stripMarkdownForAttr(text))
			if summary == "" {
				summary = "Details"
			}
			inner := r.renderSequence(children, treeDepth+1, 0)
			if inner == "" {
				return fmt.Sprintf(":::toggle{summary=%q open=\"false\"}\n:::", summary)
			}
			return fmt.Sprintf(":::toggle{summary=%q open=\"false\"}\n%s\n:::", summary, inner)
		}
		clamped := level
		if clamped < 1 {
			clamped = 1
		}
		if clamped > 6 {
			clamped = 6
		}
		var segs []string
		if text != "" {
			segs = append(segs, strings.Repeat("#", clamped)+" "+text)
		}
		if body := r.renderSequence(children, treeDepth+1, 0); body != "" {
			segs = append(segs, body)
		}
		return strings.Join(segs, "\n\n")

	case feishuBlockText:
		var segs []string
		if blk.Text != nil {
			txt := strings.TrimSpace(renderFeishuElements(blk.Text.Elements))
			if txt != "" {
				segs = append(segs, txt)
			}
		}
		if body := r.renderSequence(children, treeDepth+1, listDepth); body != "" {
			segs = append(segs, body)
		}
		return strings.Join(segs, "\n\n")

	case feishuBlockBullet:
		indent := strings.Repeat("  ", listDepth)
		txt := ""
		if blk.Bullet != nil {
			txt = strings.TrimSpace(renderFeishuElements(blk.Bullet.Elements))
		}
		line := indent + "- " + txt
		if body := r.renderSequence(children, treeDepth+1, listDepth+1); body != "" {
			return line + "\n" + ensureIndented(body, indent+"  ")
		}
		return line

	case feishuBlockOrdered:
		indent := strings.Repeat("  ", listDepth)
		if orderedNum <= 0 {
			orderedNum = 1
		}
		txt := ""
		if blk.Ordered != nil {
			txt = strings.TrimSpace(renderFeishuElements(blk.Ordered.Elements))
		}
		line := fmt.Sprintf("%s%d. %s", indent, orderedNum, txt)
		if body := r.renderSequence(children, treeDepth+1, listDepth+1); body != "" {
			return line + "\n" + ensureIndented(body, indent+"  ")
		}
		return line

	case feishuBlockTodo:
		indent := strings.Repeat("  ", listDepth)
		txt := ""
		checked := false
		if blk.Todo != nil {
			txt = strings.TrimSpace(renderFeishuElements(blk.Todo.Elements))
			if blk.Todo.Style != nil {
				checked = blk.Todo.Style.Done
			}
		}
		mark := "[ ]"
		if checked {
			mark = "[x]"
		}
		line := indent + "- " + mark + " " + txt
		if body := r.renderSequence(children, treeDepth+1, listDepth+1); body != "" {
			return line + "\n" + ensureIndented(body, indent+"  ")
		}
		return line

	case feishuBlockCode:
		lang := ""
		codeText := ""
		if blk.Code != nil {
			if blk.Code.Style != nil {
				lang = feishuCodeLanguage(blk.Code.Style.Language, blk.Code.Style.LanguageName)
			}
			codeText = renderFeishuPlainElements(blk.Code.Elements)
		}
		fence := chooseCodeFence(codeText)
		return fmt.Sprintf("%s%s\n%s\n%s", fence, lang, strings.TrimRight(codeText, "\n"), fence)

	case feishuBlockQuote:
		var lines []string
		if blk.Quote != nil {
			txt := strings.TrimSpace(renderFeishuElements(blk.Quote.Elements))
			if txt != "" {
				for _, ln := range strings.Split(txt, "\n") {
					lines = append(lines, "> "+ln)
				}
			}
		}
		if body := r.renderSequence(children, treeDepth+1, 0); body != "" {
			for _, ln := range strings.Split(body, "\n") {
				lines = append(lines, "> "+ln)
			}
		}
		return strings.Join(lines, "\n")

	case feishuBlockQuoteContainer:
		body := r.renderSequence(children, treeDepth+1, 0)
		if body == "" {
			return ""
		}
		rawLines := strings.Split(body, "\n")
		out := make([]string, len(rawLines))
		for i, ln := range rawLines {
			if strings.TrimSpace(ln) == "" {
				out[i] = ">"
			} else {
				out[i] = "> " + ln
			}
		}
		return strings.Join(out, "\n")

	case feishuBlockEquation:
		expr := ""
		if blk.Equation != nil {
			expr = strings.TrimSpace(renderFeishuPlainElements(blk.Equation.Elements))
		}
		if expr == "" {
			return ""
		}
		return "$$\n" + expr + "\n$$"

	case feishuBlockCallout:
		tone := "note"
		icon := ""
		if blk.Callout != nil {
			tone = feishuCalloutTone(blk.Callout.BackgroundColor, blk.Callout.BorderColor)
			icon = escapeDirectiveAttr(strings.TrimSpace(blk.Callout.EmojiID))
		}
		attrs := []string{fmt.Sprintf(`tone=%q`, tone)}
		if icon != "" {
			attrs = append(attrs, fmt.Sprintf(`icon=%q`, icon))
		}
		inner := r.renderSequence(children, treeDepth+1, 0)
		if inner == "" {
			return fmt.Sprintf(":::callout{%s}\n:::", strings.Join(attrs, " "))
		}
		return fmt.Sprintf(":::callout{%s}\n%s\n:::", strings.Join(attrs, " "), inner)

	case feishuBlockGrid:
		var colBlocks []*feishuDocBlock
		for _, cid := range children {
			if cb, ok := r.byID[cid]; ok && !r.visited[cid] {
				colBlocks = append(colBlocks, cb)
			}
		}
		if len(colBlocks) == 0 {
			return ""
		}
		ratios := make([]string, 0, len(colBlocks))
		allRatiosPresent := true
		for _, cb := range colBlocks {
			if cb.GridColumn != nil && cb.GridColumn.WidthRatio > 0 {
				ratios = append(ratios, strconv.Itoa(cb.GridColumn.WidthRatio))
			} else {
				allRatiosPresent = false
			}
		}
		colParts := make([]string, 0, len(colBlocks))
		for _, cb := range colBlocks {
			r.visited[cb.BlockID] = true
			inner := r.renderSequence(r.childrenMap[cb.BlockID], treeDepth+1, 0)
			if inner == "" {
				colParts = append(colParts, "::::column\n::::")
			} else {
				colParts = append(colParts, "::::column\n"+inner+"\n::::")
			}
		}
		header := ":::columns"
		if allRatiosPresent && len(ratios) == len(colBlocks) {
			header += fmt.Sprintf(`{ratios="%s"}`, strings.Join(ratios, ","))
		}
		return header + "\n" + strings.Join(colParts, "\n") + "\n:::"

	case feishuBlockGridColumn:
		inner := r.renderSequence(children, treeDepth+1, 0)
		if inner == "" {
			return "::::column\n::::"
		}
		return "::::column\n" + inner + "\n::::"

	case feishuBlockToggle, feishuBlockFold:
		tb := blk.Toggle
		if tb == nil {
			tb = blk.Fold
		}
		summary := ""
		if tb != nil {
			summary = escapeDirectiveAttr(stripMarkdownForAttr(renderFeishuElements(tb.Elements)))
		}
		if summary == "" {
			summary = "Details"
		}
		inner := r.renderSequence(children, treeDepth+1, 0)
		if inner == "" {
			return fmt.Sprintf(":::toggle{summary=%q open=\"false\"}\n:::", summary)
		}
		return fmt.Sprintf(":::toggle{summary=%q open=\"false\"}\n%s\n:::", summary, inner)

	case feishuBlockTable:
		return r.renderTable(blk, treeDepth)

	case feishuBlockDivider:
		return "---"

	case feishuBlockImage:
		return r.renderImage(blk)

	case feishuBlockFile:
		return r.renderFile(blk)

	case feishuBlockBitable:
		return r.renderEmbed("bitable", "Feishu Bitable", blk.Bitable)

	case feishuBlockSheet:
		return r.renderEmbed("sheet", "Feishu Sheet", blk.Sheet)

	case feishuBlockBoard:
		return r.renderEmbed("board", "Feishu Board", blk.Board)

	default:
		// Graceful fallback for unknown container blocks (including custom fold/toggle payloads).
		if blk.Toggle != nil || blk.Fold != nil {
			tb := blk.Toggle
			if tb == nil {
				tb = blk.Fold
			}
			summary := escapeDirectiveAttr(stripMarkdownForAttr(renderFeishuElements(tb.Elements)))
			if summary == "" {
				summary = "Details"
			}
			inner := r.renderSequence(children, treeDepth+1, 0)
			if inner == "" {
				return fmt.Sprintf(":::toggle{summary=%q open=\"false\"}\n:::", summary)
			}
			return fmt.Sprintf(":::toggle{summary=%q open=\"false\"}\n%s\n:::", summary, inner)
		}
		if len(children) > 0 {
			return r.renderSequence(children, treeDepth+1, listDepth)
		}
		return ""
	}
}

func (r *feishuTreeRenderer) renderTable(blk *feishuDocBlock, treeDepth int) string {
	var cellIDs []string
	var cols, rows int
	headerRow := true
	if blk.Table != nil {
		cellIDs = blk.Table.Cells
		cols = blk.Table.Property.ColumnSize
		rows = blk.Table.Property.RowSize
		if blk.Table.Property.HeaderRow != nil {
			headerRow = *blk.Table.Property.HeaderRow
		}
	}
	if len(cellIDs) == 0 {
		cellIDs = r.childrenMap[blk.BlockID]
	}
	if len(cellIDs) == 0 {
		return ""
	}
	if cols <= 0 {
		cols = len(cellIDs)
	}
	if rows <= 0 {
		rows = (len(cellIDs) + cols - 1) / cols
	}
	if rows <= 0 || cols <= 0 {
		return ""
	}

	grid := make([][]string, rows)
	for ri := 0; ri < rows; ri++ {
		grid[ri] = make([]string, cols)
		for ci := 0; ci < cols; ci++ {
			idx := ri*cols + ci
			if idx >= len(cellIDs) {
				break
			}
			cid := strings.TrimSpace(cellIDs[idx])
			if _, ok := r.byID[cid]; ok && !r.visited[cid] {
				r.visited[cid] = true
				cellMD := r.renderSequence(r.childrenMap[cid], treeDepth+1, 0)
				grid[ri][ci] = formatTableCell(cellMD)
			}
		}
	}

	var b strings.Builder
	writeRow := func(cells []string) {
		b.WriteString("| ")
		b.WriteString(strings.Join(cells, " | "))
		b.WriteString(" |")
	}
	sep := make([]string, cols)
	for i := range sep {
		sep[i] = "---"
	}

	if headerRow {
		writeRow(grid[0])
		b.WriteByte('\n')
		writeRow(sep)
		for ri := 1; ri < rows; ri++ {
			b.WriteByte('\n')
			writeRow(grid[ri])
		}
	} else {
		emptyHeader := make([]string, cols)
		writeRow(emptyHeader)
		b.WriteByte('\n')
		writeRow(sep)
		for ri := 0; ri < rows; ri++ {
			b.WriteByte('\n')
			writeRow(grid[ri])
		}
	}
	return b.String()
}

func (r *feishuTreeRenderer) renderImage(blk *feishuDocBlock) string {
	if blk.Image == nil {
		return ""
	}
	token := sanitizePathSegment(blk.Image.Token)
	if token == "" {
		token = sanitizePathSegment(blk.BlockID)
	}
	alt := ""
	if blk.Image.Caption != nil {
		alt = strings.TrimSpace(blk.Image.Caption.Content)
	}
	if alt == "" {
		alt = sanitizeAttachmentFilename(blk.Image.Name)
	}
	if alt == "" {
		alt = token
	}
	safeAlt := escapeMarkdownBracket(alt)
	placeholder := "feishu-media://" + token

	streamURL := ""
	if rawToken := strings.TrimSpace(blk.Image.Token); rawToken != "" && r.baseURL != "" {
		candidate := fmt.Sprintf("%s/open-apis/drive/v1/medias/%s/download", strings.TrimRight(r.baseURL, "/"), url.PathEscape(rawToken))
		if cleanURL, ok := sanitizeAttachmentURL(candidate, r.baseURL, r.allowCustomBase, r.egressDomains); ok {
			streamURL = cleanURL
			if _, seen := r.seenAttURL[cleanURL]; !seen {
				r.seenAttURL[cleanURL] = struct{}{}
				fname := sanitizeAttachmentFilename(blk.Image.Name)
				if fname == "" {
					fname = token + ".png"
				}
				r.attachments = append(r.attachments, extsdk.ConnectorAttachmentRef{
					StreamURL: cleanURL,
					Filename:  fname,
					MimeType:  "image/*",
				})
			}
		}
	}

	r.assets = append(r.assets, feishuAssetMeta{
		Kind:        "image",
		Token:       token,
		Name:        alt,
		MimeType:    "image/*",
		Width:       blk.Image.Width,
		Height:      blk.Image.Height,
		StreamURL:   streamURL,
		Placeholder: placeholder,
	})
	return fmt.Sprintf("![%s](%s)", safeAlt, placeholder)
}

func (r *feishuTreeRenderer) renderFile(blk *feishuDocBlock) string {
	if blk.File == nil {
		return ""
	}
	token := sanitizePathSegment(blk.File.Token)
	if token == "" {
		token = sanitizePathSegment(blk.BlockID)
	}
	name := sanitizeAttachmentFilename(blk.File.Name)
	if name == "" {
		name = token
	}
	placeholder := "feishu-media://" + token

	streamURL := ""
	if rawToken := strings.TrimSpace(blk.File.Token); rawToken != "" && r.baseURL != "" {
		candidate := fmt.Sprintf("%s/open-apis/drive/v1/medias/%s/download", strings.TrimRight(r.baseURL, "/"), url.PathEscape(rawToken))
		if cleanURL, ok := sanitizeAttachmentURL(candidate, r.baseURL, r.allowCustomBase, r.egressDomains); ok {
			streamURL = cleanURL
			if _, seen := r.seenAttURL[cleanURL]; !seen {
				r.seenAttURL[cleanURL] = struct{}{}
				sizeBytes := blk.File.Size
				if sizeBytes < 0 {
					sizeBytes = 0
				}
				r.attachments = append(r.attachments, extsdk.ConnectorAttachmentRef{
					StreamURL: cleanURL,
					Filename:  name,
					MimeType:  strings.TrimSpace(blk.File.MimeType),
					SizeBytes: sizeBytes,
				})
			}
		}
	}

	r.assets = append(r.assets, feishuAssetMeta{
		Kind:        "file",
		Token:       token,
		Name:        name,
		MimeType:    strings.TrimSpace(blk.File.MimeType),
		StreamURL:   streamURL,
		Placeholder: placeholder,
	})
	return fmt.Sprintf("[%s](%s)", escapeMarkdownBracket(name), placeholder)
}

func (r *feishuTreeRenderer) renderEmbed(kind, label string, ref *feishuTokenRefBlock) string {
	token := ""
	title := ""
	if ref != nil {
		token = sanitizeFdbResourceID(ref.Token)
		title = strings.TrimSpace(ref.Title)
	}
	if token == "" {
		token = "unknown"
	}
	uri := fmt.Sprintf("fdb://%s/ext:%s/%s/%s", r.spaceSlug, defaultFeishuSlug, kind, token)
	summary := label
	if title != "" {
		summary += ": " + title
	}
	return fmt.Sprintf(":::embed{uri=%q}\n> [%s]\n:::", uri, summary)
}

func (b *feishuDocBlock) headingPayload() (*feishuTextBlock, int) {
	switch b.BlockType {
	case feishuBlockHeading1:
		return b.Heading1, 1
	case feishuBlockHeading2:
		return b.Heading2, 2
	case feishuBlockHeading3:
		return b.Heading3, 3
	case feishuBlockHeading4:
		return b.Heading4, 4
	case feishuBlockHeading5:
		return b.Heading5, 5
	case feishuBlockHeading6:
		return b.Heading6, 6
	case feishuBlockHeading7:
		return b.Heading7, 7
	case feishuBlockHeading8:
		return b.Heading8, 8
	case feishuBlockHeading9:
		return b.Heading9, 9
	default:
		return nil, 0
	}
}

func renderFeishuElements(elements []feishuTextElement) string {
	if len(elements) == 0 {
		return ""
	}
	var b strings.Builder
	for _, el := range elements {
		switch {
		case el.TextRun != nil:
			b.WriteString(renderFeishuTextRun(el.TextRun))
		case el.Equation != nil:
			expr := strings.TrimSpace(el.Equation.Content)
			if expr != "" {
				b.WriteByte('$')
				b.WriteString(expr)
				b.WriteByte('$')
			}
		case el.MentionUser != nil:
			name := strings.TrimSpace(el.MentionUser.Name)
			if name == "" {
				name = strings.TrimSpace(el.MentionUser.UserID)
			}
			if name != "" {
				b.WriteByte('@')
				b.WriteString(name)
			}
		case el.MentionDoc != nil:
			title := strings.TrimSpace(el.MentionDoc.Title)
			if title == "" {
				title = strings.TrimSpace(el.MentionDoc.Token)
			}
			if title == "" {
				continue
			}
			if safeURL, ok := sanitizeMarkdownLinkURL(el.MentionDoc.URL); ok {
				b.WriteString("[" + escapeMarkdownBracket(title) + "](" + safeURL + ")")
			} else {
				b.WriteString(title)
			}
		case el.File != nil:
			tok := sanitizePathSegment(el.File.FileToken)
			if tok != "" {
				b.WriteString("[file:" + tok + "]")
			}
		}
	}
	return b.String()
}

func renderFeishuPlainElements(elements []feishuTextElement) string {
	var b strings.Builder
	for _, el := range elements {
		if el.TextRun != nil {
			b.WriteString(el.TextRun.Content)
		} else if el.Equation != nil {
			b.WriteString(el.Equation.Content)
		}
	}
	return b.String()
}

func renderFeishuTextRun(tr *feishuTextRun) string {
	text := tr.Content
	if text == "" {
		return ""
	}
	st := tr.TextElementStyle
	if st == nil {
		return text
	}

	// Preserve leading/trailing whitespace outside emphasis markers so Markdown renders cleanly.
	leadWS := ""
	trailWS := ""
	core := text
	if !st.InlineCode && (st.Bold || st.Italic || st.Strikethrough) {
		trimmedLeft := strings.TrimLeft(core, " \t")
		leadWS = core[:len(core)-len(trimmedLeft)]
		trimmedBoth := strings.TrimRight(trimmedLeft, " \t")
		trailWS = trimmedLeft[len(trimmedBoth):]
		core = trimmedBoth
		if core == "" {
			return text
		}
	}

	if st.InlineCode {
		core = wrapInlineCode(core)
	} else {
		if st.Strikethrough {
			core = "~~" + core + "~~"
		}
		if st.Italic {
			core = "*" + core + "*"
		}
		if st.Bold {
			core = "**" + core + "**"
		}
	}

	if st.Link != nil && strings.TrimSpace(st.Link.URL) != "" {
		if safeURL, ok := sanitizeMarkdownLinkURL(st.Link.URL); ok {
			core = "[" + core + "](" + safeURL + ")"
		}
	}
	return leadWS + core + trailWS
}

func wrapInlineCode(s string) string {
	if !strings.ContainsRune(s, '`') {
		return "`" + s + "`"
	}
	maxRun := 0
	cur := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	ticks := strings.Repeat("`", maxRun+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		return ticks + " " + s + " " + ticks
	}
	return ticks + s + ticks
}

func sanitizeMarkdownLinkURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	// Feishu DocX often percent-encodes the entire URL string (e.g. "https%3A%2F%2F...").
	if !strings.Contains(s, "://") && (strings.HasPrefix(strings.ToLower(s), "http%3a") ||
		strings.HasPrefix(strings.ToLower(s), "https%3a") ||
		strings.HasPrefix(strings.ToLower(s), "mailto%3a") ||
		strings.HasPrefix(strings.ToLower(s), "fdb%3a")) {
		if decoded, err := url.QueryUnescape(s); err == nil {
			s = strings.TrimSpace(decoded)
		}
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "file:") ||
		strings.HasPrefix(lower, "vbscript:") ||
		strings.HasPrefix(s, "//") {
		return "", false
	}
	if strings.HasPrefix(s, "#") {
		return s, true
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https":
		if u.Hostname() == "" || isForbiddenHost(u.Hostname()) {
			return "", false
		}
		return scrubURLCredentials(u), true
	case "mailto", "fdb":
		return s, true
	default:
		return "", false
	}
}

func feishuCalloutTone(bgColor, borderColor int) string {
	code := bgColor
	if code == 0 {
		code = borderColor
	}
	switch code {
	case 1, 8, 15:
		return "danger"
	case 2, 3, 9, 10:
		return "warning"
	case 4, 11:
		return "tip"
	case 5, 6, 12, 13:
		return "info"
	default:
		return "note"
	}
}

var feishuCodeLangMap = map[int]string{
	1:  "plaintext",
	2:  "abap",
	3:  "ada",
	4:  "apache",
	5:  "apex",
	6:  "assembly",
	7:  "bash",
	8:  "csharp",
	9:  "cpp",
	10: "c",
	11: "cobol",
	12: "css",
	13: "coffeescript",
	14: "d",
	15: "dart",
	16: "delphi",
	17: "django",
	18: "dockerfile",
	19: "erlang",
	20: "fortran",
	21: "foxpro",
	22: "go",
	23: "groovy",
	24: "html",
	25: "htmlbars",
	26: "http",
	27: "haskell",
	28: "json",
	29: "java",
	30: "javascript",
	31: "julia",
	32: "kotlin",
	33: "latex",
	34: "lisp",
	35: "logo",
	36: "lua",
	37: "matlab",
	38: "makefile",
	39: "markdown",
	40: "nginx",
	41: "objectivec",
	42: "openedgeabl",
	43: "php",
	44: "perl",
	45: "postscript",
	46: "powershell",
	47: "prolog",
	48: "protobuf",
	49: "python",
	50: "r",
	51: "rpg",
	52: "ruby",
	53: "rust",
	54: "sas",
	55: "scss",
	56: "sql",
	57: "scala",
	58: "scheme",
	59: "scratch",
	60: "shell",
	61: "swift",
	62: "thrift",
	63: "typescript",
	64: "vbscript",
	65: "visualbasic",
	66: "xml",
	67: "yaml",
	68: "cmake",
	69: "diff",
	70: "gherkin",
	71: "graphql",
	72: "opengl",
	73: "properties",
	74: "solidity",
	75: "toml",
}

func feishuCodeLanguage(id int, name string) string {
	if lang, ok := feishuCodeLangMap[id]; ok {
		return lang
	}
	clean := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '+' || c == '#' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func chooseCodeFence(code string) string {
	maxTicks := 2
	cur := 0
	for i := 0; i < len(code); i++ {
		if code[i] == '`' {
			cur++
			if cur > maxTicks {
				maxTicks = cur
			}
		} else {
			cur = 0
		}
	}
	return strings.Repeat("`", maxTicks+1)
}

func formatTableCell(cellMD string) string {
	s := strings.TrimSpace(cellMD)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "|", `\|`)
	lines := strings.Split(s, "\n")
	clean := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t != "" {
			clean = append(clean, t)
		}
	}
	return strings.Join(clean, "<br>")
}

func ensureIndented(body, prefix string) string {
	lines := strings.Split(body, "\n")
	for i, ln := range lines {
		if ln == "" {
			continue
		}
		if !strings.HasPrefix(ln, prefix) {
			lines[i] = prefix + ln
		}
	}
	return strings.Join(lines, "\n")
}

func escapeDirectiveAttr(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, `"`, `'`)
	return strings.TrimSpace(s)
}

func stripMarkdownForAttr(s string) string {
	return strings.TrimSpace(s)
}

func escapeMarkdownBracket(s string) string {
	r := strings.NewReplacer("[", `\[`, "]", `\]`, "\r", " ", "\n", " ")
	return strings.TrimSpace(r.Replace(s))
}

func sanitizeFdbSpaceSlug(space string) string {
	s := strings.ToLower(strings.TrimSpace(space))
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	out := strings.TrimLeft(b.String(), "-_")
	if len(out) > 64 {
		out = out[:64]
	}
	if out == "" {
		return "workspace"
	}
	return out
}

func sanitizeFdbResourceID(raw string) string {
	s := strings.TrimSpace(raw)
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		}
	}
	out := strings.Trim(b.String(), ".")
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "-")
	}
	return out
}
