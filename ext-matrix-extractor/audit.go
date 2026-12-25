package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// CompareAndAudit evaluates cross-document numeric/clause comparisons and scans red-line rules.
func CompareAndAudit(task *MatrixTask, in CompareAndAuditInput, defaultZ float64, now time.Time) *AuditReport {
	zThreshold := defaultZ
	if zThreshold <= 0 {
		zThreshold = defaultOutlierZThreshold
	}
	if in.OutlierZThreshold != nil && *in.OutlierZThreshold > 0 {
		zThreshold = *in.OutlierZThreshold
	}

	includeDefaults := len(in.Rules) == 0
	if in.IncludeDefaultRules != nil {
		includeDefaults = *in.IncludeDefaultRules
	}

	rules := make([]RedLineRule, 0, len(in.Rules)+len(task.Columns))
	rules = append(rules, in.Rules...)
	if includeDefaults {
		rules = append(rules, buildDefaultRedLineRules(task.Columns)...)
	}

	comparisons := make([]ColumnComparison, 0, len(task.Columns))
	outlierCount := 0
	inconsistentCols := 0

	for _, col := range task.Columns {
		cc := compareColumn(task.Rows, col, zThreshold)
		outlierCount += len(cc.Outliers)
		if cc.Inconsistent {
			inconsistentCols++
		}
		comparisons = append(comparisons, cc)
	}

	findings := make([]RiskFinding, 0)
	rowRisk := make(map[string]string, len(task.Rows))
	for _, r := range task.Rows {
		rowRisk[r.DocID] = RiskNone
	}

	for idx, rule := range rules {
		rID := strings.TrimSpace(rule.RuleID)
		if rID == "" {
			rID = fmt.Sprintf("rule-%02d", idx+1)
		}
		rName := strings.TrimSpace(rule.Name)
		if rName == "" {
			rName = fmt.Sprintf("%s %s", rule.ColumnKey, rule.Operator)
		}
		sev := normalizeSeverity(rule.Severity)

		for _, row := range task.Rows {
			cell := row.Cells[rule.ColumnKey]
			triggered, detail := evaluateRedLineRule(rule, cell)
			if !triggered {
				continue
			}
			msg := strings.TrimSpace(rule.Message)
			if msg == "" {
				msg = detail
			}
			finding := RiskFinding{
				RuleID:    rID,
				RuleName:  rName,
				DocID:     row.DocID,
				Filename:  row.Filename,
				ColumnKey: rule.ColumnKey,
				Severity:  sev,
				Message:   msg,
			}
			if cell != nil {
				finding.ActualValue = cell.Value
				if cell.NormalizedNumber != nil {
					v := *cell.NormalizedNumber
					finding.NormalizedNumber = &v
				}
				finding.PageNumber = cell.PageNumber
				finding.CharStart = cell.CharStart
				finding.CharEnd = cell.CharEnd
				finding.SourceSnippet = cell.SourceSnippet
			}
			findings = append(findings, finding)

			if riskRank(sev) > riskRank(rowRisk[row.DocID]) {
				rowRisk[row.DocID] = sev
			}
		}
	}

	summary := AuditSummary{
		TotalFindings:       len(findings),
		OutlierCount:        outlierCount,
		InconsistentColumns: inconsistentCols,
	}
	for _, f := range findings {
		switch f.Severity {
		case RiskHigh:
			summary.HighRiskCount++
		case RiskMedium:
			summary.MediumRiskCount++
		case RiskLow:
			summary.LowRiskCount++
		}
	}

	return &AuditReport{
		MatrixID:          task.MatrixID,
		GeneratedAt:       now.UTC(),
		DocumentCount:     len(task.Rows),
		ColumnComparisons: comparisons,
		RiskFindings:      findings,
		RowRiskSummary:    rowRisk,
		Summary:           summary,
	}
}

func buildDefaultRedLineRules(cols []ColumnSpec) []RedLineRule {
	rules := make([]RedLineRule, 0)
	for _, col := range cols {
		kind := col.CanonicalType()
		switch kind {
		case "payment_term":
			rules = append(rules, RedLineRule{
				RuleID:    "default-payment-days-gt-60",
				Name:      "Payment cycle exceeds 60 days",
				ColumnKey: col.Key,
				Operator:  "gt",
				Threshold: floatPtr(60),
				Severity:  RiskHigh,
				Message:   fmt.Sprintf("%s exceeds 60 days", col.DisplayTitle()),
			})
		case "penalty":
			rules = append(rules, RedLineRule{
				RuleID:    "default-penalty-cap-absent",
				Name:      "Missing or uncapped penalty/liability clause",
				ColumnKey: col.Key,
				Operator:  "clause_absent",
				Severity:  RiskHigh,
				Message:   fmt.Sprintf("%s indicates missing or uncapped liability", col.DisplayTitle()),
			})
		}
		if col.Required {
			rules = append(rules, RedLineRule{
				RuleID:    "default-required-" + col.Key,
				Name:      "Required field missing",
				ColumnKey: col.Key,
				Operator:  "missing",
				Severity:  RiskMedium,
				Message:   fmt.Sprintf("required field %s is missing", col.DisplayTitle()),
			})
		}
	}
	return rules
}

func evaluateRedLineRule(rule RedLineRule, cell *CellValue) (bool, string) {
	op := strings.ToLower(strings.TrimSpace(rule.Operator))

	switch op {
	case "missing":
		if cell == nil || !cell.Found || strings.TrimSpace(cell.Value) == "" {
			return true, fmt.Sprintf("field %s is missing", rule.ColumnKey)
		}
		return false, ""

	case "clause_absent":
		if cell == nil || !cell.Found {
			return true, fmt.Sprintf("clause %s not found in document", rule.ColumnKey)
		}
		if cell.ClausePresent != nil && !*cell.ClausePresent {
			return true, fmt.Sprintf("clause %s is explicitly uncapped or absent (%s)", rule.ColumnKey, cell.Value)
		}
		return false, ""

	case "clause_present":
		if cell != nil && cell.ClausePresent != nil && *cell.ClausePresent {
			return true, fmt.Sprintf("clause %s is present (%s)", rule.ColumnKey, cell.Value)
		}
		return false, ""

	case "contains":
		if cell == nil || !cell.Found {
			return false, ""
		}
		target := strings.ToLower(strings.TrimSpace(rule.TargetValue))
		if target == "" {
			return false, ""
		}
		if strings.Contains(strings.ToLower(cell.Value), target) || strings.Contains(strings.ToLower(cell.SourceSnippet), target) {
			return true, fmt.Sprintf("field %s contains %q", rule.ColumnKey, rule.TargetValue)
		}
		return false, ""

	case "not_contains":
		if cell == nil || !cell.Found {
			return true, fmt.Sprintf("field %s missing expected text %q", rule.ColumnKey, rule.TargetValue)
		}
		target := strings.ToLower(strings.TrimSpace(rule.TargetValue))
		if target == "" {
			return false, ""
		}
		if !strings.Contains(strings.ToLower(cell.Value), target) && !strings.Contains(strings.ToLower(cell.SourceSnippet), target) {
			return true, fmt.Sprintf("field %s does not contain %q", rule.ColumnKey, rule.TargetValue)
		}
		return false, ""

	case "exceeds_baseline_pct":
		if cell == nil || cell.NormalizedNumber == nil || rule.Baseline == nil || *rule.Baseline == 0 {
			return false, ""
		}
		pct := 0.0
		if rule.Threshold != nil {
			pct = *rule.Threshold
		}
		limit := *rule.Baseline * (1.0 + pct/100.0)
		if *cell.NormalizedNumber > limit {
			return true, fmt.Sprintf("value %.2f exceeds baseline %.2f by more than %.1f%%", *cell.NormalizedNumber, *rule.Baseline, pct)
		}
		return false, ""

	case "gt", "gte", "lt", "lte", "eq", "neq":
		if cell == nil || cell.NormalizedNumber == nil {
			// Fallback string eq/neq when target_value is provided.
			if (op == "eq" || op == "neq") && strings.TrimSpace(rule.TargetValue) != "" {
				actual := ""
				if cell != nil {
					actual = strings.TrimSpace(cell.Value)
				}
				eq := strings.EqualFold(actual, strings.TrimSpace(rule.TargetValue))
				if op == "eq" && eq {
					return true, fmt.Sprintf("field %s equals %q", rule.ColumnKey, rule.TargetValue)
				}
				if op == "neq" && !eq {
					return true, fmt.Sprintf("field %s (%q) != %q", rule.ColumnKey, actual, rule.TargetValue)
				}
			}
			return false, ""
		}
		limitPtr := rule.Threshold
		if limitPtr == nil {
			limitPtr = rule.Baseline
		}
		if limitPtr == nil {
			return false, ""
		}
		v := *cell.NormalizedNumber
		limit := *limitPtr
		switch op {
		case "gt":
			if v > limit {
				return true, fmt.Sprintf("value %.4g > %.4g", v, limit)
			}
		case "gte":
			if v >= limit {
				return true, fmt.Sprintf("value %.4g >= %.4g", v, limit)
			}
		case "lt":
			if v < limit {
				return true, fmt.Sprintf("value %.4g < %.4g", v, limit)
			}
		case "lte":
			if v <= limit {
				return true, fmt.Sprintf("value %.4g <= %.4g", v, limit)
			}
		case "eq":
			if math.Abs(v-limit) < 1e-9 {
				return true, fmt.Sprintf("value %.4g == %.4g", v, limit)
			}
		case "neq":
			if math.Abs(v-limit) >= 1e-9 {
				return true, fmt.Sprintf("value %.4g != %.4g", v, limit)
			}
		}
		return false, ""

	default:
		return false, ""
	}
}

func compareColumn(rows []*MatrixRow, col ColumnSpec, zThreshold float64) ColumnComparison {
	kind := col.CanonicalType()
	cc := ColumnComparison{
		ColumnKey:      col.Key,
		ColumnTitle:    col.DisplayTitle(),
		ColumnType:     kind,
		DistinctValues: make(map[string][]string),
	}

	type numEntry struct {
		row  *MatrixRow
		cell *CellValue
		val  float64
	}
	var nums []numEntry

	for _, r := range rows {
		cell := r.Cells[col.Key]
		if cell == nil || !cell.Found {
			continue
		}
		bucket := canonicalGroupKey(kind, cell)
		if bucket != "" {
			cc.DistinctValues[bucket] = append(cc.DistinctValues[bucket], r.DocID)
		}
		if cell.NormalizedNumber != nil {
			nums = append(nums, numEntry{
				row:  r,
				cell: cell,
				val:  *cell.NormalizedNumber,
			})
		}
	}

	if len(cc.DistinctValues) > 1 {
		cc.Inconsistent = true
		keys := make([]string, 0, len(cc.DistinctValues))
		for k := range cc.DistinctValues {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s (%d)", k, len(cc.DistinctValues[k])))
		}
		cc.InconsistencySummary = strings.Join(parts, " vs ")
	}

	cc.NumericCount = len(nums)
	if len(nums) == 0 {
		return cc
	}

	minIdx, maxIdx := 0, 0
	sum := 0.0
	for i, e := range nums {
		sum += e.val
		if e.val < nums[minIdx].val {
			minIdx = i
		}
		if e.val > nums[maxIdx].val {
			maxIdx = i
		}
	}

	cc.Min = &DocMetricRef{
		DocID:            nums[minIdx].row.DocID,
		Filename:         nums[minIdx].row.Filename,
		Value:            nums[minIdx].cell.Value,
		NormalizedNumber: nums[minIdx].val,
		PageNumber:       nums[minIdx].cell.PageNumber,
	}
	cc.Max = &DocMetricRef{
		DocID:            nums[maxIdx].row.DocID,
		Filename:         nums[maxIdx].row.Filename,
		Value:            nums[maxIdx].cell.Value,
		NormalizedNumber: nums[maxIdx].val,
		PageNumber:       nums[maxIdx].cell.PageNumber,
	}

	mean := sum / float64(len(nums))
	cc.Mean = floatPtr(roundTo(mean, 4))

	spread := nums[maxIdx].val - nums[minIdx].val
	cc.Spread = floatPtr(roundTo(spread, 4))
	if nums[minIdx].val > 0 {
		cc.SpreadPercent = floatPtr(roundTo((spread/nums[minIdx].val)*100.0, 2))
	}

	variance := 0.0
	for _, e := range nums {
		diff := e.val - mean
		variance += diff * diff
	}
	stdDev := math.Sqrt(variance / float64(len(nums)))
	cc.StdDev = floatPtr(roundTo(stdDev, 4))

	if len(nums) >= 3 && stdDev > 1e-9 {
		for i, e := range nums {
			z := (e.val - mean) / stdDev
			absZ := math.Abs(z)

			// Compute leave-one-out peer mean and peer stddev so 3-4 document batches
			// with one extreme quote still reliably flag the outlier.
			peerSum := sum - e.val
			peerMean := peerSum / float64(len(nums)-1)
			peerVar := 0.0
			for j, other := range nums {
				if j == i {
					continue
				}
				d := other.val - peerMean
				peerVar += d * d
			}
			peerStd := math.Sqrt(peerVar / float64(len(nums)-1))

			devPct := 0.0
			if math.Abs(peerMean) > 1e-9 {
				devPct = ((e.val - peerMean) / math.Abs(peerMean)) * 100.0
			}

			isOutlier := absZ >= zThreshold
			if !isOutlier && peerStd > 1e-9 && math.Abs(e.val-peerMean)/peerStd >= 3.0 && absZ >= 1.15 {
				isOutlier = true
			}
			if !isOutlier && math.Abs(devPct) >= 35.0 && absZ >= 1.15 {
				isOutlier = true
			}

			if isOutlier {
				dir := "above"
				if e.val < mean {
					dir = "below"
				}
				cc.Outliers = append(cc.Outliers, OutlierFinding{
					DocID:            e.row.DocID,
					Filename:         e.row.Filename,
					Value:            e.cell.Value,
					NormalizedNumber: e.val,
					Mean:             roundTo(mean, 4),
					PeerMean:         roundTo(peerMean, 4),
					DeviationPct:     roundTo(devPct, 2),
					ZScore:           roundTo(z, 3),
					Direction:        dir,
					PageNumber:       e.cell.PageNumber,
					SourceSnippet:    e.cell.SourceSnippet,
				})
			}
		}
	}

	return cc
}

func canonicalGroupKey(kind string, cell *CellValue) string {
	switch kind {
	case "penalty":
		if cell.ClausePresent != nil {
			if !*cell.ClausePresent {
				return "uncapped/absent"
			}
			if cell.NormalizedNumber != nil {
				return fmt.Sprintf("present(%.4g)", *cell.NormalizedNumber)
			}
			return "present"
		}
	case "payment_term":
		if cell.NormalizedNumber != nil {
			return fmt.Sprintf("%.0fdays", *cell.NormalizedNumber)
		}
	case "tax_rate":
		if cell.NormalizedNumber != nil {
			return fmt.Sprintf("%.4g%%", *cell.NormalizedNumber)
		}
	case "amount":
		if cell.NormalizedNumber != nil {
			if cell.Currency != "" {
				return fmt.Sprintf("%s %.2f", cell.Currency, *cell.NormalizedNumber)
			}
			return fmt.Sprintf("%.2f", *cell.NormalizedNumber)
		}
	}
	return strings.TrimSpace(cell.Value)
}
