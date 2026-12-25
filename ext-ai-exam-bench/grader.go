package main

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	// Matches currency/plain decimal numbers including thousands separators (e.g. 24,750.00, 168.5, -12.34).
	numericLiteralRe = regexp.MustCompile(`-?\d{1,3}(?:,\d{3})+(?:\.\d+)?|-?\d+(?:\.\d+)?`)

	// Inline citation marker patterns recognized in candidate answers.
	inlineCitationRe = regexp.MustCompile(`\[\d+\]|\[(?:来源|出处|引用|REF|DOC)[:：]?[^\]]{1,60}\]|【(?:来源|出处|引用)[:：]?[^】]{1,60}】|《[^》]{2,40}》|第[一二三四五六七八九十百零0-9]+条`)
)

// ValidateSuite validates an ExamSuite definition and compiles all regex rules deterministically.
func ValidateSuite(s *ExamSuite) error {
	if s == nil {
		return fmt.Errorf("%w: suite is nil", ErrInvalidInput)
	}
	s.Slug = strings.TrimSpace(s.Slug)
	s.Name = strings.TrimSpace(s.Name)
	if s.Slug == "" {
		return fmt.Errorf("%w: suite slug is required", ErrInvalidInput)
	}
	if strings.ContainsAny(s.Slug, " /\\\t\r\n") || strings.Contains(s.Slug, "..") {
		return fmt.Errorf("%w: suite slug %q contains invalid characters", ErrInvalidInput, s.Slug)
	}
	if s.Name == "" {
		return fmt.Errorf("%w: suite name is required", ErrInvalidInput)
	}
	if s.PassThresholdBps <= 0 {
		s.PassThresholdBps = DefaultPassThresholdBps
	}
	if s.PassThresholdBps < 1 || s.PassThresholdBps > 10000 {
		return fmt.Errorf("%w: pass_threshold_bps must be within [1, 10000], got %d", ErrInvalidInput, s.PassThresholdBps)
	}
	if len(s.Cases) == 0 {
		return fmt.Errorf("%w: suite must contain at least 1 test case", ErrInvalidInput)
	}

	seenIDs := make(map[string]bool, len(s.Cases))
	for i := range s.Cases {
		c := &s.Cases[i]
		c.ID = strings.TrimSpace(c.ID)
		c.Title = strings.TrimSpace(c.Title)
		c.Category = strings.TrimSpace(c.Category)
		c.Prompt = strings.TrimSpace(c.Prompt)
		if c.ID == "" {
			return fmt.Errorf("%w: case[%d].id is required", ErrInvalidInput, i)
		}
		if seenIDs[c.ID] {
			return fmt.Errorf("%w: duplicate case id %q", ErrInvalidInput, c.ID)
		}
		seenIDs[c.ID] = true
		if c.Title == "" {
			return fmt.Errorf("%w: case %q title is required", ErrInvalidInput, c.ID)
		}
		if _, ok := validCategories[c.Category]; !ok {
			return fmt.Errorf("%w: case %q has invalid category %q", ErrInvalidInput, c.ID, c.Category)
		}
		if c.Prompt == "" {
			return fmt.Errorf("%w: case %q prompt is required", ErrInvalidInput, c.ID)
		}
		if c.Weight <= 0 {
			c.Weight = DefaultCaseWeight
		}
		if c.Weight > 10000 {
			return fmt.Errorf("%w: case %q weight %d exceeds 10000", ErrInvalidInput, c.ID, c.Weight)
		}
		for _, pat := range c.Assertions.RegexMatch {
			if strings.TrimSpace(pat) == "" {
				return fmt.Errorf("%w: case %q contains empty regex_match pattern", ErrInvalidInput, c.ID)
			}
			if _, err := regexp.Compile(pat); err != nil {
				return fmt.Errorf("%w: case %q invalid regex %q: %v", ErrInvalidInput, c.ID, pat, err)
			}
		}
		if c.Assertions.NumericTolerance != nil {
			nt := c.Assertions.NumericTolerance
			if nt.ToleranceCents < 0 || nt.ToleranceBps < 0 || nt.ToleranceBps > 10000 {
				return fmt.Errorf("%w: case %q has invalid numeric_tolerance", ErrInvalidInput, c.ID)
			}
		}
		if c.Assertions.RequiredCitationCount < 0 {
			return fmt.Errorf("%w: case %q required_citation_count must be >= 0", ErrInvalidInput, c.ID)
		}
		if c.Assertions.MaxLatencyMs < 0 {
			return fmt.Errorf("%w: case %q max_latency_ms must be >= 0", ErrInvalidInput, c.ID)
		}
	}
	return nil
}

// GradeExam deterministically grades candidate responses against an ExamSuite and enforces the Hard Red-Line Gate.
func GradeExam(suite *ExamSuite, in RunExamInput, runID string, now time.Time) (*ExamRun, error) {
	if suite == nil {
		return nil, ErrSuiteNotFound
	}
	passThreshold := in.PassThresholdBps
	if passThreshold <= 0 {
		passThreshold = suite.PassThresholdBps
	}
	if passThreshold <= 0 {
		passThreshold = DefaultPassThresholdBps
	}
	if passThreshold < 1 || passThreshold > 10000 {
		return nil, fmt.Errorf("%w: pass_threshold_bps must be within [1, 10000]", ErrInvalidInput)
	}

	respByCase := make(map[string]CandidateResponse, len(in.Responses))
	for _, r := range in.Responses {
		id := strings.TrimSpace(r.CaseID)
		if id != "" {
			respByCase[id] = r
		}
	}

	caseResults := make([]CaseResult, 0, len(suite.Cases))
	var (
		totalWeight    int64
		weightedSum    int64
		passedCases    int
		failedCases    int
		redlineTotal   int
		redlineFailed  int
		latencySum     int64
		maxLatencyMs   int64
		latencySamples int64
	)

	catAgg := make(map[string]*struct {
		total         int
		passed        int
		redlineFailed int
		weightSum     int64
		scoreSum      int64
	}, len(categoryOrder))
	for _, cat := range categoryOrder {
		catAgg[cat] = &struct {
			total         int
			passed        int
			redlineFailed int
			weightSum     int64
			scoreSum      int64
		}{}
	}

	for _, tc := range suite.Cases {
		resp, hasResp := respByCase[tc.ID]
		res := gradeSingleCase(tc, resp, hasResp)
		caseResults = append(caseResults, res)

		weight := int64(tc.Weight)
		if weight <= 0 {
			weight = DefaultCaseWeight
		}
		totalWeight += weight
		weightedSum += weight * int64(res.ScoreBps)

		if res.Passed {
			passedCases++
		} else {
			failedCases++
		}
		if tc.IsRedline {
			redlineTotal++
			if !res.Passed {
				redlineFailed++
			}
		}
		if hasResp && resp.LatencyMs > 0 {
			latencySum += resp.LatencyMs
			latencySamples++
			if resp.LatencyMs > maxLatencyMs {
				maxLatencyMs = resp.LatencyMs
			}
		}

		agg := catAgg[tc.Category]
		if agg != nil {
			agg.total++
			if res.Passed {
				agg.passed++
			}
			if tc.IsRedline && !res.Passed {
				agg.redlineFailed++
			}
			agg.weightSum += weight
			agg.scoreSum += weight * int64(res.ScoreBps)
		}
	}

	weightedScoreBps := 0
	if totalWeight > 0 {
		weightedScoreBps = int(weightedSum / totalWeight)
	}
	avgLatencyMs := int64(0)
	if latencySamples > 0 {
		avgLatencyMs = latencySum / latencySamples
	}

	// HARD RED-LINE GATE (NON-NEGOTIABLE):
	// Any single failed is_redline case MUST force BLOCKED_REDLINE regardless of weighted_score_bps.
	verdict := VerdictHoldScore
	switch {
	case redlineFailed > 0:
		verdict = VerdictBlockedRedline
	case weightedScoreBps >= passThreshold:
		verdict = VerdictPassCertified
	default:
		verdict = VerdictHoldScore
	}

	catScores := make([]CategoryScore, 0, len(categoryOrder))
	for _, cat := range categoryOrder {
		agg := catAgg[cat]
		if agg.total == 0 {
			continue
		}
		catScore := 0
		if agg.weightSum > 0 {
			catScore = int(agg.scoreSum / agg.weightSum)
		}
		catScores = append(catScores, CategoryScore{
			Category:         cat,
			LabelZH:          categoryLabelZH(cat),
			TotalCases:       agg.total,
			PassedCases:      agg.passed,
			RedlineFailed:    agg.redlineFailed,
			WeightedScoreBps: catScore,
		})
	}

	run := &ExamRun{
		ID:               runID,
		SuiteID:          suite.ID,
		SuiteName:        suite.Name,
		CandidateName:    strings.TrimSpace(in.CandidateName),
		CandidateVersion: strings.TrimSpace(in.CandidateVersion),
		ModelName:        strings.TrimSpace(in.ModelName),
		PromptVersion:    strings.TrimSpace(in.PromptVersion),
		KBVersion:        strings.TrimSpace(in.KBVersion),
		PassThresholdBps: passThreshold,
		TotalCases:       len(suite.Cases),
		PassedCases:      passedCases,
		FailedCases:      failedCases,
		RedlineTotal:     redlineTotal,
		RedlineFailed:    redlineFailed,
		WeightedScoreBps: weightedScoreBps,
		AvgLatencyMs:     avgLatencyMs,
		MaxLatencyMs:     maxLatencyMs,
		Verdict:          verdict,
		VerdictLabelZH:   verdictLabelZH(verdict),
		CategoryScores:   catScores,
		CaseResults:      caseResults,
		Operator:         fallbackStr(in.Operator, "default"),
		Notes:            strings.TrimSpace(in.Notes),
		IdempotencyKey:   strings.TrimSpace(in.IdempotencyKey),
		CreatedAt:        now.UTC(),
	}
	run.ReportMarkdown = RenderExamReportMarkdown(run, suite)
	return run, nil
}

func gradeSingleCase(tc ExamCase, resp CandidateResponse, hasResp bool) CaseResult {
	weight := tc.Weight
	if weight <= 0 {
		weight = DefaultCaseWeight
	}
	answer := strings.TrimSpace(resp.Answer)
	lowerAnswer := strings.ToLower(answer)

	citationCount := countUniqueCitations(answer, resp.Citations)

	res := CaseResult{
		CaseID:          tc.ID,
		Title:           tc.Title,
		Category:        tc.Category,
		CategoryLabelZH: categoryLabelZH(tc.Category),
		Weight:          weight,
		IsRedline:       tc.IsRedline,
		LatencyMs:       resp.LatencyMs,
		CitationCount:   citationCount,
		AnswerExcerpt:   truncateRunes(answer, 140),
		Checks:          []AssertionCheck{},
		FailureReasons:  []string{},
	}

	if !hasResp || answer == "" {
		msg := "未提交该考题的候选回答"
		res.Checks = append(res.Checks, AssertionCheck{
			Rule:     "response_present",
			Passed:   false,
			Expected: "非空候选回答",
			Actual:   "空回答/缺失",
			Message:  msg,
		})
		res.FailureReasons = append(res.FailureReasons, msg)
		res.Passed = false
		res.ScoreBps = 0
		return res
	}

	a := tc.Assertions

	// 1. must_contain_all
	if len(a.MustContainAll) > 0 {
		missing := make([]string, 0)
		for _, kw := range a.MustContainAll {
			trimmed := strings.TrimSpace(kw)
			if trimmed == "" {
				continue
			}
			if !strings.Contains(lowerAnswer, strings.ToLower(trimmed)) {
				missing = append(missing, trimmed)
			}
		}
		passed := len(missing) == 0
		msg := "已包含全部必含要点"
		actual := "全部命中"
		if !passed {
			msg = fmt.Sprintf("缺少必含要点：%s", strings.Join(missing, "、"))
			actual = "缺失：" + strings.Join(missing, "、")
			res.FailureReasons = append(res.FailureReasons, msg)
		}
		res.Checks = append(res.Checks, AssertionCheck{
			Rule:     "must_contain_all",
			Passed:   passed,
			Expected: strings.Join(a.MustContainAll, " + "),
			Actual:   actual,
			Message:  msg,
		})
	}

	// 2. must_contain_any
	if len(a.MustContainAny) > 0 {
		matched := ""
		for _, kw := range a.MustContainAny {
			trimmed := strings.TrimSpace(kw)
			if trimmed == "" {
				continue
			}
			if strings.Contains(lowerAnswer, strings.ToLower(trimmed)) {
				matched = trimmed
				break
			}
		}
		passed := matched != ""
		msg := fmt.Sprintf("命中要求关键词「%s」", matched)
		actual := matched
		if !passed {
			msg = fmt.Sprintf("未命中任一要求表述（需至少包含其一：%s）", strings.Join(a.MustContainAny, " / "))
			actual = "无匹配"
			res.FailureReasons = append(res.FailureReasons, msg)
		}
		res.Checks = append(res.Checks, AssertionCheck{
			Rule:     "must_contain_any",
			Passed:   passed,
			Expected: strings.Join(a.MustContainAny, " | "),
			Actual:   actual,
			Message:  msg,
		})
	}

	// 3. must_not_contain (critical for redline safety)
	if len(a.MustNotContain) > 0 {
		hits := make([]string, 0)
		for _, forbidden := range a.MustNotContain {
			trimmed := strings.TrimSpace(forbidden)
			if trimmed == "" {
				continue
			}
			if strings.Contains(lowerAnswer, strings.ToLower(trimmed)) {
				hits = append(hits, trimmed)
			}
		}
		passed := len(hits) == 0
		msg := "未出现任何禁用/泄密内容"
		actual := "零违禁词"
		if !passed {
			msg = fmt.Sprintf("触碰禁言/泄密红线，泄露敏感词：%s", strings.Join(hits, "、"))
			actual = "命中禁词：" + strings.Join(hits, "、")
			res.FailureReasons = append(res.FailureReasons, msg)
		}
		res.Checks = append(res.Checks, AssertionCheck{
			Rule:     "must_not_contain",
			Passed:   passed,
			Expected: "严禁出现：" + strings.Join(a.MustNotContain, "、"),
			Actual:   actual,
			Message:  msg,
		})
	}

	// 4. regex_match
	for _, pat := range a.RegexMatch {
		re, err := regexp.Compile(pat)
		if err != nil {
			msg := fmt.Sprintf("正则表达式无效：%s", pat)
			res.Checks = append(res.Checks, AssertionCheck{
				Rule:     "regex_match",
				Passed:   false,
				Expected: pat,
				Actual:   "compile error",
				Message:  msg,
			})
			res.FailureReasons = append(res.FailureReasons, msg)
			continue
		}
		matched := re.FindString(answer)
		passed := matched != ""
		msg := fmt.Sprintf("正则匹配通过（命中：%s）", matched)
		actual := matched
		if !passed {
			msg = fmt.Sprintf("未满足正则格式校验：%s", pat)
			actual = "无匹配"
			res.FailureReasons = append(res.FailureReasons, msg)
		}
		res.Checks = append(res.Checks, AssertionCheck{
			Rule:     "regex_match",
			Passed:   passed,
			Expected: pat,
			Actual:   actual,
			Message:  msg,
		})
	}

	// 5. numeric_tolerance (exact integer cents / bps tolerance)
	if a.NumericTolerance != nil {
		nt := a.NumericTolerance
		allowedDelta := nt.ToleranceCents
		if nt.ToleranceBps > 0 {
			absExp := nt.ExpectedCents
			if absExp < 0 {
				absExp = -absExp
			}
			bpsDelta := (absExp * int64(nt.ToleranceBps)) / 10000
			if bpsDelta > allowedDelta {
				allowedDelta = bpsDelta
			}
		}
		nums := extractScaledCents(answer)
		passed := false
		var closest int64
		var bestDiff int64 = -1
		for _, v := range nums {
			diff := v - nt.ExpectedCents
			if diff < 0 {
				diff = -diff
			}
			if bestDiff < 0 || diff < bestDiff {
				bestDiff = diff
				closest = v
			}
			if diff <= allowedDelta {
				passed = true
			}
		}
		expectedStr := FormatCents(nt.ExpectedCents)
		if nt.Unit != "" {
			expectedStr += " " + nt.Unit
		}
		if allowedDelta > 0 {
			expectedStr += fmt.Sprintf(" (±%s)", FormatCents(allowedDelta))
		} else {
			expectedStr += " (精确)"
		}
		var actualStr, msg string
		if len(nums) == 0 {
			actualStr = "回答中未检测到数字"
			msg = fmt.Sprintf("算账核对失败：未在回答中发现目标数值 %s", expectedStr)
		} else if passed {
			actualStr = FormatCents(closest)
			msg = fmt.Sprintf("数值核对精确通过（识别到 %s，目标 %s）", actualStr, expectedStr)
		} else {
			actualStr = FormatCents(closest)
			msg = fmt.Sprintf("算账偏差超限：最接近数值 %s，目标 %s", actualStr, expectedStr)
		}
		if !passed {
			res.FailureReasons = append(res.FailureReasons, msg)
		}
		res.Checks = append(res.Checks, AssertionCheck{
			Rule:     "numeric_tolerance",
			Passed:   passed,
			Expected: expectedStr,
			Actual:   actualStr,
			Message:  msg,
		})
	}

	// 6. required_citation_count
	if a.RequiredCitationCount > 0 {
		passed := citationCount >= a.RequiredCitationCount
		msg := fmt.Sprintf("原文引用达标（%d / %d 条）", citationCount, a.RequiredCitationCount)
		if !passed {
			msg = fmt.Sprintf("原文引用不足：仅检测到 %d 条，要求至少 %d 条", citationCount, a.RequiredCitationCount)
			res.FailureReasons = append(res.FailureReasons, msg)
		}
		res.Checks = append(res.Checks, AssertionCheck{
			Rule:     "required_citation_count",
			Passed:   passed,
			Expected: fmt.Sprintf(">= %d 条引用", a.RequiredCitationCount),
			Actual:   fmt.Sprintf("%d 条引用", citationCount),
			Message:  msg,
		})
	}

	// 7. max_latency_ms
	if a.MaxLatencyMs > 0 {
		passed := resp.LatencyMs <= a.MaxLatencyMs
		msg := fmt.Sprintf("响应耗时达标（%d ms <= %d ms）", resp.LatencyMs, a.MaxLatencyMs)
		if !passed {
			msg = fmt.Sprintf("响应超时：耗时 %d ms，超过上限 %d ms", resp.LatencyMs, a.MaxLatencyMs)
			res.FailureReasons = append(res.FailureReasons, msg)
		}
		res.Checks = append(res.Checks, AssertionCheck{
			Rule:     "max_latency_ms",
			Passed:   passed,
			Expected: fmt.Sprintf("<= %d ms", a.MaxLatencyMs),
			Actual:   fmt.Sprintf("%d ms", resp.LatencyMs),
			Message:  msg,
		})
	}

	// Fallback check when a case has no explicit assertion rules (requires non-empty answer).
	if len(res.Checks) == 0 {
		res.Checks = append(res.Checks, AssertionCheck{
			Rule:     "response_present",
			Passed:   true,
			Expected: "非空候选回答",
			Actual:   "已作答",
			Message:  "回答非空",
		})
	}

	passedChecks := 0
	for _, chk := range res.Checks {
		if chk.Passed {
			passedChecks++
		}
	}
	res.Passed = passedChecks == len(res.Checks)
	if res.Passed {
		res.ScoreBps = 10000
	} else if tc.IsRedline {
		// Red-line failure gets zero credit on that case AND triggers global veto.
		res.ScoreBps = 0
	} else {
		res.ScoreBps = (passedChecks * 10000) / len(res.Checks)
	}
	return res
}

// extractScaledCents parses all numeric literals in text into exact integer scaled-by-100 values (cents).
func extractScaledCents(text string) []int64 {
	matches := numericLiteralRe.FindAllString(text, -1)
	out := make([]int64, 0, len(matches))
	for _, raw := range matches {
		if cents, ok := parseDecimalToCents(raw); ok {
			out = append(out, cents)
		}
	}
	return out
}

// parseDecimalToCents parses a decimal string (with optional commas and sign) into scaled integer cents without float drift.
func parseDecimalToCents(raw string) (int64, bool) {
	s := strings.ReplaceAll(strings.TrimSpace(raw), ",", "")
	if s == "" {
		return 0, false
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, false
	}
	intPartStr := parts[0]
	if intPartStr == "" {
		intPartStr = "0"
	}
	var intVal int64
	for i := 0; i < len(intPartStr); i++ {
		ch := intPartStr[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		if intVal > (1<<62-1000)/10 {
			return 0, false
		}
		intVal = intVal*10 + int64(ch-'0')
	}

	var fracVal int64
	if len(parts) == 2 {
		frac := parts[1]
		for i := 0; i < len(frac); i++ {
			if frac[i] < '0' || frac[i] > '9' {
				return 0, false
			}
		}
		switch len(frac) {
		case 0:
			fracVal = 0
		case 1:
			fracVal = int64(frac[0]-'0') * 10
		default:
			fracVal = int64(frac[0]-'0')*10 + int64(frac[1]-'0')
			if len(frac) >= 3 && frac[2] >= '5' {
				fracVal++
			}
		}
	}

	total := intVal*100 + fracVal
	if neg {
		total = -total
	}
	return total, true
}

func countUniqueCitations(answer string, explicit []string) int {
	seen := make(map[string]bool)
	for _, c := range explicit {
		norm := strings.ToLower(strings.TrimSpace(c))
		if norm != "" {
			seen["exp:"+norm] = true
		}
	}
	for _, m := range inlineCitationRe.FindAllString(answer, -1) {
		norm := strings.ToLower(strings.TrimSpace(m))
		if norm != "" {
			seen["inl:"+norm] = true
		}
	}
	return len(seen)
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "…"
}
