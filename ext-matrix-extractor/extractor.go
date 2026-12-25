package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const maxCustomPatternLen = 512

var (
	// Amount patterns: currency prefix or suffix + digits + optional Chinese/English magnitude units.
	reAmountWithPrefix = regexp.MustCompile(`(?i)(?:RMB|CNY|USD|EUR|GBP|HKD|JPY|人民币|美元|欧元|英镑|港币|日元|HK\$|US\$|¥|￥|\$|€|£)\s*([0-9]{1,3}(?:,[0-9]{3})*(?:\.[0-9]+)?|[0-9]+(?:\.[0-9]+)?)\s*(亿元|亿|万元|万|千元|千|元|M|K)?`)
	reAmountWithSuffix = regexp.MustCompile(`(?i)([0-9]{1,3}(?:,[0-9]{3})*(?:\.[0-9]+)?|[0-9]+(?:\.[0-9]+)?)\s*(亿元|亿|万元|万|千元|千|元|RMB|CNY|USD|EUR|GBP|HKD|JPY|美元|欧元|英镑|港币|日元)`)
	rePlainNumber      = regexp.MustCompile(`([0-9]{1,3}(?:,[0-9]{3})*(?:\.[0-9]+)?|[0-9]+(?:\.[0-9]+)?)`)

	// Percentage / tax rate patterns.
	rePercentNumber = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)\s*%`)
	rePercentCN     = regexp.MustCompile(`百分之([零一二两三四五六七八九十百0-9]+(?:\.[0-9]+)?)`)

	// Date patterns.
	reDateISO     = regexp.MustCompile(`\b(20\d{2}|19\d{2})[-/.](0?[1-9]|1[0-2])[-/.](0?[1-9]|[12]\d|3[01])\b`)
	reDateCN      = regexp.MustCompile(`(20\d{2}|19\d{2})\s*年\s*(0?[1-9]|1[0-2])\s*月\s*(0?[1-9]|[12]\d|3[01])\s*日`)
	reDateEnglish = regexp.MustCompile(`(?i)\b(Jan(?:uary)?|Feb(?:ruary)?|Mar(?:ch)?|Apr(?:il)?|May|Jun(?:e)?|Jul(?:y)?|Aug(?:ust)?|Sep(?:tember)?|Oct(?:ober)?|Nov(?:ember)?|Dec(?:ember)?)\s+([0-3]?\d)(?:st|nd|rd|th)?,?\s+(20\d{2}|19\d{2})\b`)

	// Payment terms / credit period patterns.
	rePaymentNet      = regexp.MustCompile(`(?i)\b(?:net|n|t\s*\+)\s*[-:]?\s*(\d{1,3})\s*(?:days?|d)?\b`)
	rePaymentDaysCN   = regexp.MustCompile(`(?:月结|账期|付款周期|结算周期|货到后|收到发票后|验收后|签收后|开票后|交付后)?\s*[：:]?\s*(\d{1,3})\s*(?:个)?(?:自然日|工作日|天|日)(?:内)?(?:付款|结算|支付)?`)
	rePaymentMonthsCN = regexp.MustCompile(`(?:月结|账期|付款周期|结算周期|验收后|货到后)?\s*[：:]?\s*(\d{1,2})\s*个月`)
	rePaymentDaysEN   = regexp.MustCompile(`(?i)(?:within|net|payment\s+in|due\s+in)\s+(\d{1,3})\s+(?:calendar\s+|business\s+|working\s+)?days?`)

	// Party A / Party B patterns.
	rePartyA = regexp.MustCompile(`(?im)(?:甲方|买方|采购方|需方|委托方|发包方|Buyer|Client|Customer|Party\s*A)(?:\s*[（(][^）)\n]{1,20}[）)])?\s*[：:]\s*([^\n\r;；。]{2,120})`)
	rePartyB = regexp.MustCompile(`(?im)(?:乙方|卖方|供应方|供方|受托方|承包方|Seller|Supplier|Vendor|Party\s*B)(?:\s*[（(][^）)\n]{1,20}[）)])?\s*[：:]\s*([^\n\r;；。]{2,120})`)

	// Built-in default keywords for specific business field types.
	defaultAmountKeywords  = []string{"含税总价", "含税总额", "合同总价", "合同金额", "总金额", "合计金额", "报价总额", "发票金额", "总价", "Grand Total", "Total Amount", "Contract Value", "Total Price", "Subtotal", "Amount", "单价", "Unit Price"}
	defaultTaxKeywords     = []string{"增值税税率", "增值税率", "税率", "增值税", "Tax Rate", "VAT Rate", "VAT", "GST"}
	defaultDateKeywords    = []string{"签订日期", "签署日期", "生效日期", "开票日期", "交货日期", "报价日期", "有效期至", "到期日", "Effective Date", "Signed Date", "Invoice Date", "Delivery Date", "Date"}
	defaultPaymentKeywords = []string{"付款周期", "付款条件", "付款账期", "结算周期", "结算方式", "账期", "月结", "Payment Terms", "Payment Cycle", "Credit Period", "Net"}

	defaultPenaltyNegative = []string{
		"无违约上限", "无赔偿上限", "不设上限", "无上限", "不设赔偿上限", "无责任上限", "不限制赔偿", "无违约金条款",
		"no liability cap", "unlimited liability", "without cap", "no cap on liability", "no penalty clause",
	}
	defaultPenaltyPositive = []string{
		"违约金上限", "赔偿上限", "违约责任上限", "违约金", "违约责任", "滞纳金", "赔偿责任",
		"liability cap", "capped at", "liquidated damages", "penalty", "indemnity cap",
	}
)

type compiledColumn struct {
	spec ColumnSpec
	kind string
	re   *regexp.Regexp
}

type matchSpan struct {
	value            string
	normalizedNumber *float64
	currency         string
	clausePresent    *bool
	confidence       float64
	pageNumber       int
	byteStart        int
	byteEnd          int
	pageText         string
}

// ExtractionEngine executes bounded concurrent extraction across documents.
type ExtractionEngine struct {
	maxWorkers   int
	maxDocuments int
	now          func() time.Time
}

// NewExtractionEngine creates a configured extraction engine.
func NewExtractionEngine(maxWorkers, maxDocuments int, now func() time.Time) *ExtractionEngine {
	if maxWorkers <= 0 {
		maxWorkers = defaultMaxWorkers
	}
	if maxDocuments <= 0 {
		maxDocuments = defaultMaxDocuments
	}
	if now == nil {
		now = time.Now
	}
	return &ExtractionEngine{
		maxWorkers:   maxWorkers,
		maxDocuments: maxDocuments,
		now:          now,
	}
}

// ExtractBatch concurrently extracts all columns for all documents using a bounded worker pool.
func (e *ExtractionEngine) ExtractBatch(ctx context.Context, in CreateAndExtractInput, matrixID string) (*MatrixTask, error) {
	if len(in.Documents) == 0 {
		return nil, errors.New("at least one document is required")
	}
	if len(in.Documents) > e.maxDocuments {
		return nil, fmt.Errorf("document count %d exceeds max_documents limit %d", len(in.Documents), e.maxDocuments)
	}
	if len(in.Columns) == 0 {
		return nil, errors.New("at least one column specification is required")
	}

	compiledCols, normalizedCols, err := compileColumns(in.Columns)
	if err != nil {
		return nil, err
	}

	// Validate and normalize document IDs up front.
	seenDocs := make(map[string]struct{}, len(in.Documents))
	docs := make([]DocumentInput, len(in.Documents))
	for i, doc := range in.Documents {
		d := doc
		d.DocID = strings.TrimSpace(d.DocID)
		if d.DocID == "" {
			d.DocID = fmt.Sprintf("doc-%03d", i+1)
		}
		if _, dup := seenDocs[d.DocID]; dup {
			return nil, fmt.Errorf("duplicate doc_id %q", d.DocID)
		}
		seenDocs[d.DocID] = struct{}{}
		if strings.TrimSpace(d.Filename) == "" {
			if strings.TrimSpace(d.Title) != "" {
				d.Filename = strings.TrimSpace(d.Title)
			} else {
				d.Filename = d.DocID
			}
		}
		docs[i] = d
	}

	workers := e.maxWorkers
	if in.Workers > 0 && in.Workers < workers {
		workers = in.Workers
	}
	if workers > len(docs) {
		workers = len(docs)
	}
	if workers < 1 {
		workers = 1
	}

	started := e.now()
	rows := make([]*MatrixRow, len(docs))

	type job struct {
		idx int
		doc DocumentInput
	}
	jobs := make(chan job, len(docs))
	for i, d := range docs {
		jobs <- job{idx: i, doc: d}
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		firstErr error
		errMu    sync.Mutex
	)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if ctx != nil && ctx.Err() != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = ctx.Err()
					}
					errMu.Unlock()
					return
				}
				rows[j.idx] = extractDocumentRow(j.doc, compiledCols)
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}

	totalCells := len(rows) * len(normalizedCols)
	extractedCells := 0
	for _, r := range rows {
		for _, col := range normalizedCols {
			if c := r.Cells[col.Key]; c != nil && c.Found {
				extractedCells++
			}
		}
	}

	now := e.now().UTC()
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "Document Matrix " + now.Format("2006-01-02 15:04:05")
	}

	return &MatrixTask{
		MatrixID:    matrixID,
		Name:        name,
		Description: strings.TrimSpace(in.Description),
		Status:      "completed",
		CreatedAt:   now,
		UpdatedAt:   now,
		Columns:     normalizedCols,
		Rows:        rows,
		Stats: ExtractionStats{
			DocumentCount:  len(rows),
			ColumnCount:    len(normalizedCols),
			TotalCells:     totalCells,
			ExtractedCells: extractedCells,
			MissingCells:   totalCells - extractedCells,
			WorkerCount:    workers,
			DurationMS:     e.now().Sub(started).Milliseconds(),
		},
	}, nil
}

func compileColumns(cols []ColumnSpec) ([]compiledColumn, []ColumnSpec, error) {
	seen := make(map[string]struct{}, len(cols))
	compiled := make([]compiledColumn, 0, len(cols))
	normalized := make([]ColumnSpec, 0, len(cols))

	for i, raw := range cols {
		col := raw
		col.Key = strings.TrimSpace(col.Key)
		if col.Key == "" {
			return nil, nil, fmt.Errorf("columns[%d].key is required", i)
		}
		if _, dup := seen[col.Key]; dup {
			return nil, nil, fmt.Errorf("duplicate column key %q", col.Key)
		}
		seen[col.Key] = struct{}{}
		col.Title = col.DisplayTitle()

		kind := col.CanonicalType()
		var re *regexp.Regexp
		if strings.TrimSpace(col.Pattern) != "" {
			if len(col.Pattern) > maxCustomPatternLen {
				return nil, nil, fmt.Errorf("column %q regex pattern exceeds max length %d", col.Key, maxCustomPatternLen)
			}
			var err error
			re, err = regexp.Compile(col.Pattern)
			if err != nil {
				return nil, nil, fmt.Errorf("column %q invalid regex pattern: %w", col.Key, err)
			}
		} else if kind == "regex" {
			return nil, nil, fmt.Errorf("column %q of type regex requires a non-empty pattern", col.Key)
		}

		compiled = append(compiled, compiledColumn{
			spec: col,
			kind: kind,
			re:   re,
		})
		normalized = append(normalized, col)
	}
	return compiled, normalized, nil
}

func extractDocumentRow(doc DocumentInput, cols []compiledColumn) *MatrixRow {
	pages := doc.NormalizedPages()
	cells := make(map[string]*CellValue, len(cols))
	for _, col := range cols {
		cells[col.spec.Key] = extractCell(pages, col)
	}

	var metaCopy map[string]string
	if len(doc.Metadata) > 0 {
		metaCopy = make(map[string]string, len(doc.Metadata))
		for k, v := range doc.Metadata {
			metaCopy[k] = v
		}
	}

	return &MatrixRow{
		DocID:     doc.DocID,
		Filename:  doc.Filename,
		Title:     strings.TrimSpace(doc.Title),
		PageCount: len(pages),
		Cells:     cells,
		RiskLevel: RiskNone,
		Metadata:  metaCopy,
	}
}

func extractCell(pages []PageInput, col compiledColumn) *CellValue {
	if len(pages) == 0 {
		return &CellValue{ColumnKey: col.spec.Key}
	}

	var best *matchSpan
	if col.re != nil {
		best = extractByRegex(pages, col)
	} else {
		switch col.kind {
		case "amount":
			best = extractAmount(pages, col.spec)
		case "tax_rate":
			best = extractPercent(pages, col.spec)
		case "date":
			best = extractDate(pages, col.spec)
		case "payment_term":
			best = extractPaymentTerm(pages, col.spec)
		case "penalty":
			best = extractPenaltyClause(pages, col.spec)
		case "party_a":
			best = extractParty(pages, rePartyA, col.spec)
		case "party_b":
			best = extractParty(pages, rePartyB, col.spec)
		default:
			best = extractByKeywords(pages, col.spec)
		}
	}

	if best == nil {
		return &CellValue{
			ColumnKey: col.spec.Key,
			Found:     false,
		}
	}

	charStart := utf8.RuneCountInString(best.pageText[:best.byteStart])
	charEnd := utf8.RuneCountInString(best.pageText[:best.byteEnd])
	snippet := buildSnippet(best.pageText, best.byteStart, best.byteEnd, defaultSnippetRadius)

	return &CellValue{
		ColumnKey:        col.spec.Key,
		Value:            strings.TrimSpace(best.value),
		NormalizedNumber: best.normalizedNumber,
		Currency:         best.currency,
		ClausePresent:    best.clausePresent,
		Found:            true,
		Confidence:       roundTo(best.confidence, 3),
		PageNumber:       best.pageNumber,
		CharStart:        charStart,
		CharEnd:          charEnd,
		SourceSnippet:    snippet,
	}
}

func extractByRegex(pages []PageInput, col compiledColumn) *matchSpan {
	group := col.spec.CaptureGroup
	for _, pg := range pages {
		text := pg.Text
		if text == "" {
			continue
		}
		// If keywords are specified, try matching near a keyword first.
		if len(col.spec.Keywords) > 0 {
			for _, kw := range col.spec.Keywords {
				for _, kwIdx := range findAllKeywordBytes(text, kw) {
					winStart := kwIdx
					winEnd := minInt(len(text), kwIdx+240)
					if span := findRegexInWindow(pg, winStart, winEnd, col.re, group, 0.96); span != nil {
						return span
					}
				}
			}
		}
		if span := findRegexInWindow(pg, 0, len(text), col.re, group, 0.90); span != nil {
			return span
		}
	}
	return nil
}

func findRegexInWindow(pg PageInput, winStart, winEnd int, re *regexp.Regexp, group int, conf float64) *matchSpan {
	sub := pg.Text[winStart:winEnd]
	loc := re.FindStringSubmatchIndex(sub)
	if loc == nil {
		return nil
	}
	g := group
	if g == 0 && len(loc) >= 4 && loc[2] >= 0 && loc[3] > loc[2] {
		g = 1
	}
	startIdx, endIdx := loc[0], loc[1]
	if g > 0 && len(loc) >= (g+1)*2 && loc[g*2] >= 0 && loc[g*2+1] >= loc[g*2] {
		startIdx, endIdx = loc[g*2], loc[g*2+1]
	}
	absStart := winStart + startIdx
	absEnd := winStart + endIdx
	val := strings.TrimSpace(pg.Text[absStart:absEnd])
	if val == "" {
		return nil
	}
	var num *float64
	if parsed, ok := parseLooseNumber(val); ok {
		num = &parsed
	}
	return &matchSpan{
		value:            val,
		normalizedNumber: num,
		confidence:       conf,
		pageNumber:       pg.PageNumber,
		byteStart:        absStart,
		byteEnd:          absEnd,
		pageText:         pg.Text,
	}
}

func extractAmount(pages []PageInput, spec ColumnSpec) *matchSpan {
	keywords := spec.Keywords
	if len(keywords) == 0 {
		keywords = defaultAmountKeywords
	}
	// Pass 1: Anchored to keywords (line or nearby window).
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		for kwRank, kw := range keywords {
			for _, kwIdx := range findAllKeywordBytes(pg.Text, kw) {
				winEnd := lineOrWindowEnd(pg.Text, kwIdx, 140)
				if span := matchAmountInSlice(pg, kwIdx+len(kw), winEnd, 0.95-float64(minInt(kwRank, 5))*0.01, true); span != nil {
					return span
				}
			}
		}
	}
	// Pass 2: Any explicit currency-tagged amount across pages.
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		if span := matchAmountInSlice(pg, 0, len(pg.Text), 0.78, false); span != nil {
			return span
		}
	}
	return nil
}

func matchAmountInSlice(pg PageInput, start, end int, conf float64, allowPlainNumber bool) *matchSpan {
	if start >= end || start < 0 || end > len(pg.Text) {
		return nil
	}
	sub := pg.Text[start:end]

	if loc := reAmountWithPrefix.FindStringSubmatchIndex(sub); loc != nil {
		raw := sub[loc[0]:loc[1]]
		numStr := sub[loc[2]:loc[3]]
		unit := ""
		if loc[4] >= 0 && loc[5] > loc[4] {
			unit = sub[loc[4]:loc[5]]
		}
		if val, ok := parseNumberWithUnit(numStr, unit); ok {
			curr := detectCurrency(raw)
			return &matchSpan{
				value:            strings.TrimSpace(raw),
				normalizedNumber: &val,
				currency:         curr,
				confidence:       conf,
				pageNumber:       pg.PageNumber,
				byteStart:        start + loc[0],
				byteEnd:          start + loc[1],
				pageText:         pg.Text,
			}
		}
	}

	if loc := reAmountWithSuffix.FindStringSubmatchIndex(sub); loc != nil {
		raw := sub[loc[0]:loc[1]]
		numStr := sub[loc[2]:loc[3]]
		unit := sub[loc[4]:loc[5]]
		if val, ok := parseNumberWithUnit(numStr, unit); ok {
			curr := detectCurrency(raw)
			return &matchSpan{
				value:            strings.TrimSpace(raw),
				normalizedNumber: &val,
				currency:         curr,
				confidence:       conf - 0.02,
				pageNumber:       pg.PageNumber,
				byteStart:        start + loc[0],
				byteEnd:          start + loc[1],
				pageText:         pg.Text,
			}
		}
	}

	if allowPlainNumber {
		if loc := rePlainNumber.FindStringSubmatchIndex(sub); loc != nil {
			raw := sub[loc[0]:loc[1]]
			if val, ok := parseLooseNumber(raw); ok {
				return &matchSpan{
					value:            strings.TrimSpace(raw),
					normalizedNumber: &val,
					currency:         detectCurrency(sub),
					confidence:       conf - 0.08,
					pageNumber:       pg.PageNumber,
					byteStart:        start + loc[0],
					byteEnd:          start + loc[1],
					pageText:         pg.Text,
				}
			}
		}
	}
	return nil
}

func extractPercent(pages []PageInput, spec ColumnSpec) *matchSpan {
	keywords := spec.Keywords
	if len(keywords) == 0 {
		keywords = defaultTaxKeywords
	}
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		for _, kw := range keywords {
			for _, kwIdx := range findAllKeywordBytes(pg.Text, kw) {
				winEnd := lineOrWindowEnd(pg.Text, kwIdx, 100)
				if span := matchPercentInSlice(pg, kwIdx, winEnd, 0.95); span != nil {
					return span
				}
			}
		}
	}
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		if span := matchPercentInSlice(pg, 0, len(pg.Text), 0.78); span != nil {
			return span
		}
	}
	return nil
}

func matchPercentInSlice(pg PageInput, start, end int, conf float64) *matchSpan {
	if start >= end {
		return nil
	}
	sub := pg.Text[start:end]
	if loc := rePercentNumber.FindStringSubmatchIndex(sub); loc != nil {
		raw := strings.TrimSpace(sub[loc[0]:loc[1]])
		numStr := sub[loc[2]:loc[3]]
		if val, err := strconv.ParseFloat(numStr, 64); err == nil {
			return &matchSpan{
				value:            raw,
				normalizedNumber: &val,
				confidence:       conf,
				pageNumber:       pg.PageNumber,
				byteStart:        start + loc[0],
				byteEnd:          start + loc[1],
				pageText:         pg.Text,
			}
		}
	}
	if loc := rePercentCN.FindStringSubmatchIndex(sub); loc != nil {
		raw := strings.TrimSpace(sub[loc[0]:loc[1]])
		cnNum := sub[loc[2]:loc[3]]
		if val, ok := parseChineseOrDigitNumber(cnNum); ok {
			return &matchSpan{
				value:            raw,
				normalizedNumber: &val,
				confidence:       conf - 0.04,
				pageNumber:       pg.PageNumber,
				byteStart:        start + loc[0],
				byteEnd:          start + loc[1],
				pageText:         pg.Text,
			}
		}
	}
	return nil
}

func extractDate(pages []PageInput, spec ColumnSpec) *matchSpan {
	keywords := spec.Keywords
	if len(keywords) == 0 {
		keywords = defaultDateKeywords
	}
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		for _, kw := range keywords {
			for _, kwIdx := range findAllKeywordBytes(pg.Text, kw) {
				winEnd := lineOrWindowEnd(pg.Text, kwIdx, 100)
				if span := matchDateInSlice(pg, kwIdx, winEnd, 0.95); span != nil {
					return span
				}
			}
		}
	}
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		if span := matchDateInSlice(pg, 0, len(pg.Text), 0.80); span != nil {
			return span
		}
	}
	return nil
}

func matchDateInSlice(pg PageInput, start, end int, conf float64) *matchSpan {
	if start >= end {
		return nil
	}
	sub := pg.Text[start:end]
	if loc := reDateISO.FindStringSubmatchIndex(sub); loc != nil {
		y, _ := strconv.Atoi(sub[loc[2]:loc[3]])
		m, _ := strconv.Atoi(sub[loc[4]:loc[5]])
		d, _ := strconv.Atoi(sub[loc[6]:loc[7]])
		return &matchSpan{
			value:      fmt.Sprintf("%04d-%02d-%02d", y, m, d),
			confidence: conf,
			pageNumber: pg.PageNumber,
			byteStart:  start + loc[0],
			byteEnd:    start + loc[1],
			pageText:   pg.Text,
		}
	}
	if loc := reDateCN.FindStringSubmatchIndex(sub); loc != nil {
		y, _ := strconv.Atoi(sub[loc[2]:loc[3]])
		m, _ := strconv.Atoi(sub[loc[4]:loc[5]])
		d, _ := strconv.Atoi(sub[loc[6]:loc[7]])
		return &matchSpan{
			value:      fmt.Sprintf("%04d-%02d-%02d", y, m, d),
			confidence: conf,
			pageNumber: pg.PageNumber,
			byteStart:  start + loc[0],
			byteEnd:    start + loc[1],
			pageText:   pg.Text,
		}
	}
	if loc := reDateEnglish.FindStringSubmatchIndex(sub); loc != nil {
		monthStr := strings.ToLower(sub[loc[2]:loc[3]])
		d, _ := strconv.Atoi(sub[loc[4]:loc[5]])
		y, _ := strconv.Atoi(sub[loc[6]:loc[7]])
		if m, ok := parseEnglishMonth(monthStr); ok {
			return &matchSpan{
				value:      fmt.Sprintf("%04d-%02d-%02d", y, m, d),
				confidence: conf - 0.02,
				pageNumber: pg.PageNumber,
				byteStart:  start + loc[0],
				byteEnd:    start + loc[1],
				pageText:   pg.Text,
			}
		}
	}
	return nil
}

func extractPaymentTerm(pages []PageInput, spec ColumnSpec) *matchSpan {
	keywords := spec.Keywords
	if len(keywords) == 0 {
		keywords = defaultPaymentKeywords
	}
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		for _, kw := range keywords {
			for _, kwIdx := range findAllKeywordBytes(pg.Text, kw) {
				winEnd := lineOrWindowEnd(pg.Text, kwIdx, 120)
				if span := matchPaymentInSlice(pg, kwIdx, winEnd, 0.94); span != nil {
					return span
				}
			}
		}
	}
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		if span := matchPaymentInSlice(pg, 0, len(pg.Text), 0.80); span != nil {
			return span
		}
	}
	return nil
}

func matchPaymentInSlice(pg PageInput, start, end int, conf float64) *matchSpan {
	if start >= end {
		return nil
	}
	sub := pg.Text[start:end]
	if loc := rePaymentNet.FindStringSubmatchIndex(sub); loc != nil {
		days, err := strconv.ParseFloat(sub[loc[2]:loc[3]], 64)
		if err == nil {
			return &matchSpan{
				value:            strings.TrimSpace(sub[loc[0]:loc[1]]),
				normalizedNumber: &days,
				confidence:       conf,
				pageNumber:       pg.PageNumber,
				byteStart:        start + loc[0],
				byteEnd:          start + loc[1],
				pageText:         pg.Text,
			}
		}
	}
	if loc := rePaymentDaysEN.FindStringSubmatchIndex(sub); loc != nil {
		days, err := strconv.ParseFloat(sub[loc[2]:loc[3]], 64)
		if err == nil {
			return &matchSpan{
				value:            strings.TrimSpace(sub[loc[0]:loc[1]]),
				normalizedNumber: &days,
				confidence:       conf - 0.02,
				pageNumber:       pg.PageNumber,
				byteStart:        start + loc[0],
				byteEnd:          start + loc[1],
				pageText:         pg.Text,
			}
		}
	}
	if loc := rePaymentDaysCN.FindStringSubmatchIndex(sub); loc != nil {
		days, err := strconv.ParseFloat(sub[loc[2]:loc[3]], 64)
		if err == nil {
			return &matchSpan{
				value:            strings.TrimSpace(sub[loc[0]:loc[1]]),
				normalizedNumber: &days,
				confidence:       conf,
				pageNumber:       pg.PageNumber,
				byteStart:        start + loc[0],
				byteEnd:          start + loc[1],
				pageText:         pg.Text,
			}
		}
	}
	if loc := rePaymentMonthsCN.FindStringSubmatchIndex(sub); loc != nil {
		months, err := strconv.ParseFloat(sub[loc[2]:loc[3]], 64)
		if err == nil {
			days := months * 30.0
			return &matchSpan{
				value:            strings.TrimSpace(sub[loc[0]:loc[1]]),
				normalizedNumber: &days,
				confidence:       conf - 0.05,
				pageNumber:       pg.PageNumber,
				byteStart:        start + loc[0],
				byteEnd:          start + loc[1],
				pageText:         pg.Text,
			}
		}
	}
	return nil
}

func extractPenaltyClause(pages []PageInput, spec ColumnSpec) *matchSpan {
	negKeywords := spec.NegativeKeywords
	if len(negKeywords) == 0 {
		negKeywords = defaultPenaltyNegative
	}
	posKeywords := spec.Keywords
	if len(posKeywords) == 0 {
		posKeywords = defaultPenaltyPositive
	}

	// Pass 1: Explicit absence / uncapped wording (higher priority so "违约责任：无违约上限" is flagged absent!).
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		for _, nk := range negKeywords {
			if idx := findFirstKeywordByte(pg.Text, nk); idx >= 0 {
				end := idx + len(nk)
				sentenceStart, sentenceEnd := sentenceBounds(pg.Text, idx, end)
				val := strings.TrimSpace(pg.Text[sentenceStart:sentenceEnd])
				if val == "" {
					val = strings.TrimSpace(pg.Text[idx:end])
				}
				return &matchSpan{
					value:         val,
					clausePresent: boolPtr(false),
					confidence:    0.94,
					pageNumber:    pg.PageNumber,
					byteStart:     idx,
					byteEnd:       end,
					pageText:      pg.Text,
				}
			}
		}
	}

	// Pass 2: Positive clause match, optionally extracting penalty percentage or cap amount.
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		for _, pk := range posKeywords {
			if idx := findFirstKeywordByte(pg.Text, pk); idx >= 0 {
				end := idx + len(pk)
				sentenceStart, sentenceEnd := sentenceBounds(pg.Text, idx, end)
				sentence := strings.TrimSpace(pg.Text[sentenceStart:sentenceEnd])
				if sentence == "" {
					sentence = strings.TrimSpace(pg.Text[idx:end])
				}
				var num *float64
				var curr string
				if pSpan := matchPercentInSlice(pg, sentenceStart, sentenceEnd, 0.92); pSpan != nil {
					num = pSpan.normalizedNumber
				} else if aSpan := matchAmountInSlice(pg, sentenceStart, sentenceEnd, 0.90, false); aSpan != nil {
					num = aSpan.normalizedNumber
					curr = aSpan.currency
				}
				return &matchSpan{
					value:            sentence,
					normalizedNumber: num,
					currency:         curr,
					clausePresent:    boolPtr(true),
					confidence:       0.91,
					pageNumber:       pg.PageNumber,
					byteStart:        sentenceStart,
					byteEnd:          sentenceEnd,
					pageText:         pg.Text,
				}
			}
		}
	}

	return nil
}

func extractParty(pages []PageInput, re *regexp.Regexp, spec ColumnSpec) *matchSpan {
	if len(spec.Keywords) > 0 {
		if span := extractByKeywords(pages, spec); span != nil {
			return span
		}
	}
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		loc := re.FindStringSubmatchIndex(pg.Text)
		if loc != nil && len(loc) >= 4 && loc[2] >= 0 && loc[3] > loc[2] {
			rawStart, rawEnd := loc[2], loc[3]
			val, adjStart, adjEnd := trimPartySpan(pg.Text, rawStart, rawEnd)
			if val != "" {
				return &matchSpan{
					value:      val,
					confidence: 0.95,
					pageNumber: pg.PageNumber,
					byteStart:  adjStart,
					byteEnd:    adjEnd,
					pageText:   pg.Text,
				}
			}
		}
	}
	return nil
}

func trimPartySpan(text string, start, end int) (string, int, int) {
	sub := text[start:end]
	// Stop before inline secondary fields like "乙方：" or "地址：" or "联系方式：".
	stopMarkers := []string{"乙方", "卖方", "供应方", "地址", "联系人", "电话", "统一社会信用代码", "Seller", "Supplier", "Address", "Tel"}
	cut := len(sub)
	for _, m := range stopMarkers {
		if idx := strings.Index(sub, m); idx > 1 && idx < cut {
			cut = idx
		}
	}
	sub = sub[:cut]
	trimmedLeft := strings.TrimLeft(sub, " \t")
	leftDelta := len(sub) - len(trimmedLeft)
	trimmed := strings.TrimRight(trimmedLeft, " \t,，;；。:：")
	adjStart := start + leftDelta
	adjEnd := adjStart + len(trimmed)
	return trimmed, adjStart, adjEnd
}

func extractByKeywords(pages []PageInput, spec ColumnSpec) *matchSpan {
	keywords := spec.Keywords
	if len(keywords) == 0 {
		keywords = []string{spec.Title, spec.Key}
	}
	for _, pg := range pages {
		if pg.Text == "" {
			continue
		}
		for _, kw := range keywords {
			kw = strings.TrimSpace(kw)
			if kw == "" {
				continue
			}
			for _, idx := range findAllKeywordBytes(pg.Text, kw) {
				after := idx + len(kw)
				lineEnd := lineOrWindowEnd(pg.Text, after, 140)
				tail := pg.Text[after:lineEnd]
				// Skip optional parenthetical label and separator (: / ： / = / 为 / whitespace).
				offset := 0
				for offset < len(tail) {
					r, size := utf8.DecodeRuneInString(tail[offset:])
					if r == ' ' || r == '\t' || r == ':' || r == '：' || r == '=' || r == '为' {
						offset += size
						continue
					}
					break
				}
				valSlice := tail[offset:]
				// Trim at sentence boundary.
				endCut := len(valSlice)
				for _, sep := range []string{"\n", "\r", "。", "；", ";"} {
					if pos := strings.Index(valSlice, sep); pos >= 0 && pos < endCut {
						endCut = pos
					}
				}
				val := strings.TrimSpace(valSlice[:endCut])
				if val == "" {
					continue
				}
				absStart := after + offset
				// Align leading whitespace trim.
				leading := len(valSlice[:endCut]) - len(strings.TrimLeft(valSlice[:endCut], " \t"))
				absStart += leading
				absEnd := absStart + len(val)
				var num *float64
				if parsed, ok := parseLooseNumber(val); ok {
					num = &parsed
				}
				return &matchSpan{
					value:            val,
					normalizedNumber: num,
					confidence:       0.88,
					pageNumber:       pg.PageNumber,
					byteStart:        absStart,
					byteEnd:          absEnd,
					pageText:         pg.Text,
				}
			}
		}
	}
	return nil
}

func findAllKeywordBytes(text, kw string) []int {
	kw = strings.TrimSpace(kw)
	if kw == "" {
		return nil
	}
	lowerText := strings.ToLower(text)
	lowerKW := strings.ToLower(kw)
	// Fast path when byte lengths match (ASCII & CJK).
	if len(lowerText) == len(text) {
		var out []int
		from := 0
		for from < len(lowerText) {
			idx := strings.Index(lowerText[from:], lowerKW)
			if idx < 0 {
				break
			}
			out = append(out, from+idx)
			from += idx + len(lowerKW)
		}
		return out
	}
	// Fallback exact case-sensitive search if Unicode case folding altered byte lengths.
	var out []int
	from := 0
	for from < len(text) {
		idx := strings.Index(text[from:], kw)
		if idx < 0 {
			break
		}
		out = append(out, from+idx)
		from += idx + len(kw)
	}
	return out
}

func findFirstKeywordByte(text, kw string) int {
	hits := findAllKeywordBytes(text, kw)
	if len(hits) == 0 {
		return -1
	}
	return hits[0]
}

func lineOrWindowEnd(text string, from, maxBytes int) int {
	limit := minInt(len(text), from+maxBytes)
	if nl := strings.IndexAny(text[from:limit], "\r\n"); nl >= 0 {
		return from + nl
	}
	// Avoid splitting a multi-byte UTF-8 rune.
	for limit > from && limit < len(text) && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return limit
}

func sentenceBounds(text string, matchStart, matchEnd int) (int, int) {
	start := matchStart
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:start])
		if r == '\n' || r == '\r' || r == '。' || r == ';' || r == '；' {
			break
		}
		if matchStart-start > 120 {
			break
		}
		start -= size
	}
	end := matchEnd
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if r == '\n' || r == '\r' || r == '。' || r == ';' || r == '；' {
			break
		}
		if end-matchEnd > 140 {
			break
		}
		end += size
	}
	// Trim whitespace on bounds while preserving exact indices.
	for start < end {
		r, size := utf8.DecodeRuneInString(text[start:end])
		if r == ' ' || r == '\t' {
			start += size
			continue
		}
		break
	}
	for end > start {
		r, size := utf8.DecodeLastRuneInString(text[start:end])
		if r == ' ' || r == '\t' {
			end -= size
			continue
		}
		break
	}
	return start, end
}

func buildSnippet(text string, byteStart, byteEnd, radiusRunes int) string {
	runes := []rune(text)
	rStart := utf8.RuneCountInString(text[:byteStart])
	rEnd := utf8.RuneCountInString(text[:byteEnd])
	sStart := rStart - radiusRunes
	if sStart < 0 {
		sStart = 0
	}
	sEnd := rEnd + radiusRunes
	if sEnd > len(runes) {
		sEnd = len(runes)
	}
	snippet := strings.TrimSpace(string(runes[sStart:sEnd]))
	snippet = strings.ReplaceAll(snippet, "\r\n", " ")
	snippet = strings.ReplaceAll(snippet, "\n", " ")
	return snippet
}

func detectCurrency(raw string) string {
	u := strings.ToUpper(raw)
	switch {
	case strings.Contains(u, "USD") || strings.Contains(u, "US$") || strings.Contains(raw, "美元"):
		return "USD"
	case strings.Contains(u, "HKD") || strings.Contains(u, "HK$") || strings.Contains(raw, "港币"):
		return "HKD"
	case strings.Contains(u, "EUR") || strings.Contains(raw, "€") || strings.Contains(raw, "欧元"):
		return "EUR"
	case strings.Contains(u, "GBP") || strings.Contains(raw, "£") || strings.Contains(raw, "英镑"):
		return "GBP"
	case strings.Contains(u, "JPY") || strings.Contains(raw, "日元"):
		return "JPY"
	case strings.Contains(u, "CNY") || strings.Contains(u, "RMB") || strings.Contains(raw, "¥") || strings.Contains(raw, "￥") || strings.Contains(raw, "人民币") || strings.Contains(raw, "元"):
		return "CNY"
	case strings.Contains(raw, "$"):
		return "USD"
	default:
		return ""
	}
}

func parseNumberWithUnit(numStr, unit string) (float64, bool) {
	cleaned := strings.ReplaceAll(strings.TrimSpace(numStr), ",", "")
	val, err := strconv.ParseFloat(cleaned, 64)
	if err != nil {
		return 0, false
	}
	u := strings.ToUpper(strings.TrimSpace(unit))
	switch {
	case strings.HasPrefix(u, "亿"):
		val *= 1e8
	case strings.HasPrefix(u, "万"):
		val *= 1e4
	case strings.HasPrefix(u, "千") || u == "K":
		val *= 1e3
	case u == "M":
		val *= 1e6
	}
	return roundTo(val, 4), true
}

func parseLooseNumber(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if loc := reAmountWithPrefix.FindStringSubmatch(s); loc != nil {
		return parseNumberWithUnit(loc[1], loc[2])
	}
	if loc := reAmountWithSuffix.FindStringSubmatch(s); loc != nil {
		return parseNumberWithUnit(loc[1], loc[2])
	}
	cleaned := strings.TrimRight(strings.ReplaceAll(s, ",", ""), "%")
	val, err := strconv.ParseFloat(strings.TrimSpace(cleaned), 64)
	if err != nil {
		return 0, false
	}
	return roundTo(val, 4), true
}

func parseChineseOrDigitNumber(s string) (float64, bool) {
	if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
		return v, true
	}
	digits := map[rune]float64{
		'零': 0, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	runes := []rune(strings.TrimSpace(s))
	if len(runes) == 0 {
		return 0, false
	}
	var total, current float64
	for _, r := range runes {
		if d, ok := digits[r]; ok {
			current = d
			continue
		}
		switch r {
		case '十':
			if current == 0 {
				current = 1
			}
			total += current * 10
			current = 0
		case '百':
			if current == 0 {
				current = 1
			}
			total += current * 100
			current = 0
		default:
			return 0, false
		}
	}
	total += current
	return total, true
}

func parseEnglishMonth(m string) (int, bool) {
	switch {
	case strings.HasPrefix(m, "jan"):
		return 1, true
	case strings.HasPrefix(m, "feb"):
		return 2, true
	case strings.HasPrefix(m, "mar"):
		return 3, true
	case strings.HasPrefix(m, "apr"):
		return 4, true
	case m == "may":
		return 5, true
	case strings.HasPrefix(m, "jun"):
		return 6, true
	case strings.HasPrefix(m, "jul"):
		return 7, true
	case strings.HasPrefix(m, "aug"):
		return 8, true
	case strings.HasPrefix(m, "sep"):
		return 9, true
	case strings.HasPrefix(m, "oct"):
		return 10, true
	case strings.HasPrefix(m, "nov"):
		return 11, true
	case strings.HasPrefix(m, "dec"):
		return 12, true
	default:
		return 0, false
	}
}

func roundTo(v float64, decimals int) float64 {
	pow := math.Pow(10, float64(decimals))
	return math.Round(v*pow) / pow
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
