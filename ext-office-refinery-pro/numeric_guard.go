package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// NumericToken represents a deterministically extracted critical numeric entity
// (monetary amount, percentage, date, or clause/article identifier) for ADR-0007
// zero-tampering verification between raw coarse extraction and refined Markdown.
type NumericToken struct {
	Category  string `json:"category"`  // "amount" | "percent" | "date" | "clause"
	Raw       string `json:"raw"`       // Original text matched in document
	Canonical string `json:"canonical"` // Normalized comparison key (e.g. "amount:CNY:120000", "date:2026-03-05")
	Count     int    `json:"count"`     // Occurrence count (or missing/added delta count)
}

// NumericIntegrityReport is surfaced in FDBase 3-second human confirmation cards (ADR-0007)
// to guarantee zero silent numeric hallucination or omission during document washing/refinement.
type NumericIntegrityReport struct {
	Passed         bool           `json:"passed"`
	SourceCount    int            `json:"source_count"`
	RefinedCount   int            `json:"refined_count"`
	MatchedCount   int            `json:"matched_count"`
	MissingNumbers []NumericToken `json:"missing_numbers"`
	AddedNumbers   []NumericToken `json:"added_numbers"`
	Summary        string         `json:"summary"`
}

var (
	// 1. Dates: ISO (2026-12-25, 2026/12/25, 2026.12.25) and CJK (2026年12月25日, 2026年12月)
	reDateCJK = regexp.MustCompile(`(19\d{2}|20\d{2})\s*年\s*(\d{1,2})\s*月(?:\s*(\d{1,2})\s*[日号])?`)
	reDateISO = regexp.MustCompile(`\b(19\d{2}|20\d{2})[-/.](\d{1,2})(?:[-/.](\d{1,2}))\b`)

	// 2. Clause / Article / Section numbers:
	//    - Chinese: 第12条 / 第十二条 / 第3.2款 / 第四章 / 第五节
	//    - English / legal symbols: Article 4.2 / Section 5.1.3 / Clause 7 / §4.1
	reClauseCN = regexp.MustCompile(`第\s*([0-9]+(?:\.[0-9]+)*|[零一二三四五六七八九十百千两]+)\s*(条|款|项|章|节)`)
	reClauseEN = regexp.MustCompile(`(?i)\b(?:Article|Section|Clause|Art\.|Sec\.)\s*([0-9]+(?:\.[0-9]+)*)\b|§\s*([0-9]+(?:\.[0-9]+)*)`)

	// 3. Percentages: 15%, -3.25%, 100.0%, 百分之15, 百分之十五
	rePercentStd = regexp.MustCompile(`([+-]?\d+(?:,\d{3})*(?:\.\d+)?)\s*(%|％)`)
	rePercentCN  = regexp.MustCompile(`百分之\s*(\d+(?:\.\d+)?|[零一二三四五六七八九十百千两]+)`)

	// 4. Monetary Amounts:
	//    - Prefix currency: ¥1,234.56 / ￥50万 / $3,500.00 / €99.9 / USD 1,200 / RMB 500万 / CNY 80,000
	//    - Suffix currency/unit: 1,250,000元 / 3.5亿元 / 12.8万元 / 4800人民币 / 500美元 / 800欧元 / 120万
	reAmountPrefix = regexp.MustCompile(`(?i)(¥|￥|\$|€|£|USD|RMB|CNY|EUR|HKD|GBP)\s*([+-]?\d+(?:,\d{3})*(?:\.\d+)?)\s*(亿元|万元|千元|亿|万|元|K|M|B)?`)
	reAmountSuffix = regexp.MustCompile(`([+-]?\d+(?:,\d{3})*(?:\.\d+)?)\s*(亿元|万元|千元|人民币|美元|欧元|港元|英镑|元)`)
)

type tokenSpan struct {
	start int
	end   int
}

func spanOverlaps(used []tokenSpan, s, e int) bool {
	for _, u := range used {
		if s < u.end && e > u.start {
			return true
		}
	}
	return false
}

// VerifyNumericIntegrity deterministically extracts monetary amounts, percentages, dates, and
// clause numbers from both sourceText (coarse/raw) and refinedText (washed Markdown), returning
// exact multiset diffs (MissingNumbers / AddedNumbers) with zero false positives for benign
// formatting normalization (e.g., "¥1,200.00" == "¥1200", "2026年03月05日" == "2026-03-05",
// "第十二条" == "第12条").
func VerifyNumericIntegrity(sourceText, refinedText string) NumericIntegrityReport {
	srcTokens := ExtractCriticalNumbers(sourceText)
	refTokens := ExtractCriticalNumbers(refinedText)

	srcMap := make(map[string]NumericToken, len(srcTokens))
	srcTotal := 0
	for _, t := range srcTokens {
		srcTotal += t.Count
		srcMap[t.Canonical] = t
	}

	refMap := make(map[string]NumericToken, len(refTokens))
	refTotal := 0
	for _, t := range refTokens {
		refTotal += t.Count
		refMap[t.Canonical] = t
	}

	missing := make([]NumericToken, 0)
	added := make([]NumericToken, 0)
	matched := 0

	for key, st := range srcMap {
		rt, ok := refMap[key]
		if !ok {
			missing = append(missing, st)
			continue
		}
		if st.Count <= rt.Count {
			matched += st.Count
		} else {
			matched += rt.Count
			diff := st
			diff.Count = st.Count - rt.Count
			missing = append(missing, diff)
		}
	}

	for key, rt := range refMap {
		st, ok := srcMap[key]
		if !ok {
			added = append(added, rt)
			continue
		}
		if rt.Count > st.Count {
			diff := rt
			diff.Count = rt.Count - st.Count
			added = append(added, diff)
		}
	}

	sort.Slice(missing, func(i, j int) bool { return missing[i].Canonical < missing[j].Canonical })
	sort.Slice(added, func(i, j int) bool { return added[i].Canonical < added[j].Canonical })

	passed := len(missing) == 0 && len(added) == 0
	summary := fmt.Sprintf("Numeric integrity PASSED: %d/%d critical numbers verified (0 missing, 0 added).", matched, srcTotal)
	if !passed {
		summary = fmt.Sprintf("Numeric integrity FAILED: %d missing and %d unexpected/added critical number group(s) detected.", len(missing), len(added))
	}

	return NumericIntegrityReport{
		Passed:         passed,
		SourceCount:    srcTotal,
		RefinedCount:   refTotal,
		MatchedCount:   matched,
		MissingNumbers: missing,
		AddedNumbers:   added,
		Summary:        summary,
	}
}

// ExtractCriticalNumbers extracts deduplicated-with-count critical numeric entities from text.
func ExtractCriticalNumbers(text string) []NumericToken {
	if strings.TrimSpace(text) == "" {
		return []NumericToken{}
	}

	var used []tokenSpan
	agg := make(map[string]NumericToken)
	add := func(cat, raw, canonical string) {
		if cur, ok := agg[canonical]; ok {
			cur.Count++
			agg[canonical] = cur
		} else {
			agg[canonical] = NumericToken{
				Category:  cat,
				Raw:       strings.TrimSpace(raw),
				Canonical: canonical,
				Count:     1,
			}
		}
	}

	// 1. Dates (highest priority so date digits are never misread as amounts or clauses).
	for _, loc := range reDateCJK.FindAllStringSubmatchIndex(text, -1) {
		if spanOverlaps(used, loc[0], loc[1]) {
			continue
		}
		used = append(used, tokenSpan{loc[0], loc[1]})
		yr := text[loc[2]:loc[3]]
		mo := pad2(text[loc[4]:loc[5]])
		if loc[6] >= 0 && loc[7] >= 0 {
			dy := pad2(text[loc[6]:loc[7]])
			add("date", text[loc[0]:loc[1]], fmt.Sprintf("date:%s-%s-%s", yr, mo, dy))
		} else {
			add("date", text[loc[0]:loc[1]], fmt.Sprintf("date:%s-%s", yr, mo))
		}
	}
	for _, loc := range reDateISO.FindAllStringSubmatchIndex(text, -1) {
		if spanOverlaps(used, loc[0], loc[1]) {
			continue
		}
		yr := text[loc[2]:loc[3]]
		moInt, err1 := strconv.Atoi(text[loc[4]:loc[5]])
		dyInt, err2 := strconv.Atoi(text[loc[6]:loc[7]])
		if err1 != nil || err2 != nil || moInt < 1 || moInt > 12 || dyInt < 1 || dyInt > 31 {
			continue
		}
		used = append(used, tokenSpan{loc[0], loc[1]})
		add("date", text[loc[0]:loc[1]], fmt.Sprintf("date:%s-%02d-%02d", yr, moInt, dyInt))
	}

	// 2. Clause / Article numbers.
	for _, loc := range reClauseCN.FindAllStringSubmatchIndex(text, -1) {
		if spanOverlaps(used, loc[0], loc[1]) {
			continue
		}
		used = append(used, tokenSpan{loc[0], loc[1]})
		numRaw := text[loc[2]:loc[3]]
		unit := text[loc[4]:loc[5]]
		numNorm := normalizeClauseNum(numRaw)
		add("clause", text[loc[0]:loc[1]], fmt.Sprintf("clause:%s:%s", normalizeClauseUnit(unit), numNorm))
	}
	for _, loc := range reClauseEN.FindAllStringSubmatchIndex(text, -1) {
		if spanOverlaps(used, loc[0], loc[1]) {
			continue
		}
		used = append(used, tokenSpan{loc[0], loc[1]})
		numRaw := ""
		if loc[2] >= 0 && loc[3] >= 0 {
			numRaw = text[loc[2]:loc[3]]
		} else if loc[4] >= 0 && loc[5] >= 0 {
			numRaw = text[loc[4]:loc[5]]
		}
		add("clause", text[loc[0]:loc[1]], fmt.Sprintf("clause:article:%s", normalizeClauseNum(numRaw)))
	}

	// 3. Percentages.
	for _, loc := range rePercentStd.FindAllStringSubmatchIndex(text, -1) {
		if spanOverlaps(used, loc[0], loc[1]) {
			continue
		}
		used = append(used, tokenSpan{loc[0], loc[1]})
		numNorm := normalizeDecimalString(text[loc[2]:loc[3]])
		add("percent", text[loc[0]:loc[1]], fmt.Sprintf("percent:%s%%", numNorm))
	}
	for _, loc := range rePercentCN.FindAllStringSubmatchIndex(text, -1) {
		if spanOverlaps(used, loc[0], loc[1]) {
			continue
		}
		used = append(used, tokenSpan{loc[0], loc[1]})
		numNorm := normalizeClauseNum(text[loc[2]:loc[3]])
		add("percent", text[loc[0]:loc[1]], fmt.Sprintf("percent:%s%%", normalizeDecimalString(numNorm)))
	}

	// 4. Monetary Amounts (prefix currency + suffix currency/unit).
	for _, loc := range reAmountPrefix.FindAllStringSubmatchIndex(text, -1) {
		if spanOverlaps(used, loc[0], loc[1]) {
			continue
		}
		used = append(used, tokenSpan{loc[0], loc[1]})
		cur := normalizeCurrency(text[loc[2]:loc[3]])
		numStr := text[loc[4]:loc[5]]
		unit := ""
		if loc[6] >= 0 && loc[7] >= 0 {
			unit = text[loc[6]:loc[7]]
		}
		scaled := scaleAmountString(numStr, unit)
		add("amount", text[loc[0]:loc[1]], fmt.Sprintf("amount:%s:%s", cur, scaled))
	}
	for _, loc := range reAmountSuffix.FindAllStringSubmatchIndex(text, -1) {
		if spanOverlaps(used, loc[0], loc[1]) {
			continue
		}
		used = append(used, tokenSpan{loc[0], loc[1]})
		numStr := text[loc[2]:loc[3]]
		unit := text[loc[4]:loc[5]]
		cur := currencyFromSuffixUnit(unit)
		scaled := scaleAmountString(numStr, unit)
		add("amount", text[loc[0]:loc[1]], fmt.Sprintf("amount:%s:%s", cur, scaled))
	}

	out := make([]NumericToken, 0, len(agg))
	for _, tok := range agg {
		out = append(out, tok)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Canonical < out[j].Canonical })
	return out
}

func pad2(s string) string {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return s
	}
	return fmt.Sprintf("%02d", n)
}

func normalizeCurrency(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "¥", "￥", "RMB", "CNY":
		return "CNY"
	case "$", "USD":
		return "USD"
	case "€", "EUR":
		return "EUR"
	case "£", "GBP":
		return "GBP"
	case "HKD":
		return "HKD"
	default:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
}

func currencyFromSuffixUnit(unit string) string {
	switch unit {
	case "美元":
		return "USD"
	case "欧元":
		return "EUR"
	case "港元":
		return "HKD"
	case "英镑":
		return "GBP"
	default:
		return "CNY"
	}
}

func scaleAmountString(numStr, unit string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(numStr), ",", "")
	val, err := strconv.ParseFloat(clean, 64)
	if err != nil {
		return normalizeDecimalString(clean)
	}
	mult := 1.0
	switch strings.ToUpper(strings.TrimSpace(unit)) {
	case "亿元", "亿":
		mult = 1e8
	case "万元", "万":
		mult = 1e4
	case "千元", "K":
		mult = 1e3
	case "M":
		mult = 1e6
	case "B":
		mult = 1e9
	}
	if mult == 1.0 {
		return normalizeDecimalString(clean)
	}
	scaled := val * mult
	return normalizeDecimalString(strconv.FormatFloat(scaled, 'f', 4, 64))
}

func normalizeDecimalString(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), ",", "")
	sign := ""
	if strings.HasPrefix(s, "+") {
		s = s[1:]
	} else if strings.HasPrefix(s, "-") {
		sign = "-"
		s = s[1:]
	}
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		intPart := strings.TrimLeft(s[:dot], "0")
		if intPart == "" {
			intPart = "0"
		}
		fracPart := strings.TrimRight(s[dot+1:], "0")
		if fracPart == "" {
			if intPart == "0" {
				return "0"
			}
			return sign + intPart
		}
		return sign + intPart + "." + fracPart
	}
	intPart := strings.TrimLeft(s, "0")
	if intPart == "" {
		return "0"
	}
	return sign + intPart
}

func normalizeClauseUnit(unit string) string {
	switch unit {
	case "条":
		return "article"
	case "款":
		return "subclause"
	case "项":
		return "item"
	case "章":
		return "chapter"
	case "节":
		return "section"
	default:
		return unit
	}
}

func normalizeClauseNum(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return s
	}
	if s[0] >= '0' && s[0] <= '9' {
		parts := strings.Split(s, ".")
		for i, p := range parts {
			parts[i] = normalizeDecimalString(p)
		}
		return strings.Join(parts, ".")
	}
	if n, ok := parseChineseSmallInt(s); ok {
		return strconv.Itoa(n)
	}
	return s
}

func parseChineseSmallInt(s string) (int, bool) {
	digits := map[rune]int{
		'零': 0, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	units := map[rune]int{
		'十': 10, '百': 100, '千': 1000,
	}
	total := 0
	cur := 0
	seen := false
	for _, r := range s {
		if d, ok := digits[r]; ok {
			cur = d
			seen = true
		} else if u, ok := units[r]; ok {
			if cur == 0 && !seen && u == 10 {
				cur = 1
			} else if cur == 0 && u == 10 {
				cur = 1
			}
			total += cur * u
			cur = 0
			seen = true
		} else {
			return 0, false
		}
	}
	total += cur
	if !seen {
		return 0, false
	}
	return total, true
}
