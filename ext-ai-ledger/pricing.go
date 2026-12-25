package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// MicroUnitsPerMajor is 1,000,000 micro-units = 1.00 major currency unit (e.g., ¥1.00 / $1.00).
	MicroUnitsPerMajor int64 = 1_000_000
	// MicroUnitsPerCent is 10,000 micro-units = 1 cent (0.01 major unit).
	MicroUnitsPerCent int64 = 10_000
)

// PricingRule defines per-1M-token rates in exact integer cents (100 = 1.00 major unit per 1M tokens).
type PricingRule struct {
	Model                 string    `json:"model"`
	Currency              string    `json:"currency"`
	InputCentsPer1M       int64     `json:"input_cents_per_1m"`
	OutputCentsPer1M      int64     `json:"output_cents_per_1m"`
	CachedInputCentsPer1M int64     `json:"cached_input_cents_per_1m"`
	UpdatedAt             time.Time `json:"updated_at,omitempty"`
}

// DefaultFallbackPricing is used when a model is absent from the configured catalog
// and the usage event does not supply an explicit cost.
var DefaultFallbackPricing = PricingRule{
	Model:                 "default",
	Currency:              "CNY",
	InputCentsPer1M:       300,
	OutputCentsPer1M:      1200,
	CachedInputCentsPer1M: 75,
}

// DefaultPricingCatalog returns the built-in enterprise model pricing catalog (exact integer cents / 1M tokens).
func DefaultPricingCatalog() []PricingRule {
	return []PricingRule{
		{Model: "deepseek-chat", Currency: "CNY", InputCentsPer1M: 200, OutputCentsPer1M: 800, CachedInputCentsPer1M: 50},
		{Model: "deepseek-reasoner", Currency: "CNY", InputCentsPer1M: 400, OutputCentsPer1M: 1600, CachedInputCentsPer1M: 100},
		{Model: "qwen-turbo", Currency: "CNY", InputCentsPer1M: 30, OutputCentsPer1M: 60, CachedInputCentsPer1M: 10},
		{Model: "qwen-plus", Currency: "CNY", InputCentsPer1M: 80, OutputCentsPer1M: 200, CachedInputCentsPer1M: 20},
		{Model: "qwen-max", Currency: "CNY", InputCentsPer1M: 240, OutputCentsPer1M: 960, CachedInputCentsPer1M: 60},
		{Model: "glm-4-plus", Currency: "CNY", InputCentsPer1M: 500, OutputCentsPer1M: 500, CachedInputCentsPer1M: 125},
		{Model: "gemini-2.5-flash", Currency: "CNY", InputCentsPer1M: 220, OutputCentsPer1M: 1800, CachedInputCentsPer1M: 55},
		{Model: "gemini-2.5-pro", Currency: "CNY", InputCentsPer1M: 900, OutputCentsPer1M: 7200, CachedInputCentsPer1M: 225},
		{Model: "gpt-4o-mini", Currency: "CNY", InputCentsPer1M: 110, OutputCentsPer1M: 440, CachedInputCentsPer1M: 55},
		{Model: "gpt-4o", Currency: "CNY", InputCentsPer1M: 1800, OutputCentsPer1M: 7200, CachedInputCentsPer1M: 900},
		{Model: "claude-haiku-3.5", Currency: "CNY", InputCentsPer1M: 580, OutputCentsPer1M: 2900, CachedInputCentsPer1M: 58},
		{Model: "claude-sonnet-4", Currency: "CNY", InputCentsPer1M: 2200, OutputCentsPer1M: 11000, CachedInputCentsPer1M: 220},
	}
}

// NormalizeModelName canonicalizes a model identifier for lookup and attribution.
func NormalizeModelName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "unknown"
	}
	return s
}

// ValidatePricingRule verifies non-empty model name and non-negative integer rates.
func ValidatePricingRule(r PricingRule) (PricingRule, error) {
	model := NormalizeModelName(r.Model)
	if model == "" || model == "unknown" {
		return PricingRule{}, errors.New("model name is required")
	}
	if r.InputCentsPer1M < 0 || r.OutputCentsPer1M < 0 || r.CachedInputCentsPer1M < 0 {
		return PricingRule{}, errors.New("token pricing rates must be non-negative")
	}
	r.Model = model
	r.Currency = normalizeCurrency(r.Currency)
	return r, nil
}

// LookupPricingRule resolves a model's pricing rule from custom + default catalog.
// Returns (rule, "catalog") if matched, or (DefaultFallbackPricing, "default_fallback") if unmatched.
func LookupPricingRule(model string, catalog map[string]PricingRule) (PricingRule, string) {
	key := NormalizeModelName(model)
	if rule, ok := catalog[key]; ok {
		return rule, "catalog"
	}
	// Prefix match for dated snapshots like "gpt-4o-2024-11-20" or "claude-sonnet-4-20250514".
	var bestKey string
	for k := range catalog {
		if strings.HasPrefix(key, k+"-") && len(k) > len(bestKey) {
			bestKey = k
		}
	}
	if bestKey != "" {
		return catalog[bestKey], "catalog"
	}
	fb := DefaultFallbackPricing
	fb.Model = key
	return fb, "default_fallback"
}

// SortedPricingRules returns a deterministic model-sorted slice from a catalog map.
func SortedPricingRules(catalog map[string]PricingRule) []PricingRule {
	out := make([]PricingRule, 0, len(catalog))
	for _, r := range catalog {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Model < out[j].Model
	})
	return out
}

// CalculateTokenCostMicro computes exact micro-units (1,000,000 = 1.00 major unit) from token counts
// and per-1M-token cent rates using big.Int arithmetic with half-away-from-zero rounding (pure integer math).
//
// Derivation:
//
//	1M tokens at R cents/1M = R * 10,000 micro-units
//	tokens at R cents/1M    = (tokens * R * 10,000) / 1,000,000 = (tokens * R) / 100 micro-units
func CalculateTokenCostMicro(inputTokens, outputTokens, cachedTokens int64, rule PricingRule) (int64, error) {
	if inputTokens < 0 || outputTokens < 0 || cachedTokens < 0 {
		return 0, errors.New("token counts must be non-negative")
	}
	if rule.InputCentsPer1M < 0 || rule.OutputCentsPer1M < 0 || rule.CachedInputCentsPer1M < 0 {
		return 0, errors.New("pricing rates must be non-negative")
	}
	sum := new(big.Int)
	term := new(big.Int)
	if inputTokens > 0 && rule.InputCentsPer1M > 0 {
		term.Mul(big.NewInt(inputTokens), big.NewInt(rule.InputCentsPer1M))
		sum.Add(sum, term)
	}
	if outputTokens > 0 && rule.OutputCentsPer1M > 0 {
		term.Mul(big.NewInt(outputTokens), big.NewInt(rule.OutputCentsPer1M))
		sum.Add(sum, term)
	}
	if cachedTokens > 0 && rule.CachedInputCentsPer1M > 0 {
		term.Mul(big.NewInt(cachedTokens), big.NewInt(rule.CachedInputCentsPer1M))
		sum.Add(sum, term)
	}
	// Half-away-from-zero division by 100: (sum + 50) / 100.
	sum.Add(sum, big.NewInt(50))
	sum.Quo(sum, big.NewInt(100))
	if !sum.IsInt64() {
		return 0, errors.New("computed micro-unit cost overflows int64")
	}
	return sum.Int64(), nil
}

// MicroToCents converts exact micro-units (10,000 = 1 cent) to integer cents using half-away-from-zero rounding.
func MicroToCents(micro int64) int64 {
	if micro == 0 {
		return 0
	}
	neg := micro < 0
	n := new(big.Int).Abs(big.NewInt(micro))
	n.Add(n, big.NewInt(MicroUnitsPerCent/2))
	n.Quo(n, big.NewInt(MicroUnitsPerCent))
	if neg {
		n.Neg(n)
	}
	return n.Int64()
}

// CentsToMicro converts exact integer cents into micro-units without overflow check issues.
func CentsToMicro(cents int64) (int64, error) {
	v := new(big.Int).Mul(big.NewInt(cents), big.NewInt(MicroUnitsPerCent))
	if !v.IsInt64() {
		return 0, errors.New("cent amount overflows int64 micro-units")
	}
	return v.Int64(), nil
}

// FlexMicro parses a decimal major-unit money value (string or json.Number) strictly into
// exact integer micro-units (1,000,000 = 1.00) using pure decimal integer arithmetic.
type FlexMicro struct {
	Set   bool
	Micro int64
}

// UnmarshalJSON implements json.Unmarshaler using exact decimal string arithmetic.
func (f *FlexMicro) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		f.Set = false
		f.Micro = 0
		return nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		if strings.TrimSpace(s) == "" {
			f.Set = false
			f.Micro = 0
			return nil
		}
		m, err := ParseDecimalToMicro(s)
		if err != nil {
			return err
		}
		f.Set = true
		f.Micro = m
		return nil
	}
	m, err := ParseDecimalToMicro(trimmed)
	if err != nil {
		return err
	}
	f.Set = true
	f.Micro = m
	return nil
}

// FlexCents parses a decimal major-unit money value (string or json.Number) strictly into
// exact integer cents (100 = 1.00) using pure decimal integer arithmetic.
type FlexCents struct {
	Set   bool
	Cents int64
}

// UnmarshalJSON implements json.Unmarshaler using exact decimal string arithmetic.
func (f *FlexCents) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		f.Set = false
		f.Cents = 0
		return nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		if strings.TrimSpace(s) == "" {
			f.Set = false
			f.Cents = 0
			return nil
		}
		c, err := ParseDecimalToCents(s)
		if err != nil {
			return err
		}
		f.Set = true
		f.Cents = c
		return nil
	}
	c, err := ParseDecimalToCents(trimmed)
	if err != nil {
		return err
	}
	f.Set = true
	f.Cents = c
	return nil
}

// ParseDecimalToMicro parses a decimal major-unit amount (e.g. "0.00125", "¥1,234.56")
// into exact integer micro-units (1,000,000 = 1.00), rounding beyond 6 decimal digits half-away-from-zero.
func ParseDecimalToMicro(raw string) (int64, error) {
	return parseDecimalScaled(raw, 6)
}

// ParseDecimalToCents parses a decimal major-unit amount (e.g. "1234.56")
// into exact integer cents (100 = 1.00), rounding beyond 2 decimal digits half-away-from-zero.
func ParseDecimalToCents(raw string) (int64, error) {
	return parseDecimalScaled(raw, 2)
}

func parseDecimalScaled(raw string, scale int) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty money amount")
	}
	s = strings.ReplaceAll(s, ",", "")
	s = strings.ReplaceAll(s, "_", "")
	s = strings.TrimLeft(s, "¥￥$€£")
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty money amount")
	}

	neg := false
	switch s[0] {
	case '-':
		neg = true
		s = s[1:]
	case '+':
		s = s[1:]
	}
	s = strings.TrimLeft(s, "¥￥$€£")
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("invalid money amount %q", raw)
	}

	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, fmt.Errorf("invalid decimal money amount %q", raw)
	}
	intPart := parts[0]
	fracPart := ""
	if len(parts) == 2 {
		fracPart = parts[1]
	}
	if intPart == "" && fracPart == "" {
		return 0, fmt.Errorf("invalid money amount %q", raw)
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, fmt.Errorf("invalid money amount %q", raw)
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return 0, fmt.Errorf("invalid money amount %q", raw)
		}
	}

	var whole int64
	if intPart != "" {
		var err error
		whole, err = strconv.ParseInt(intPart, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("money amount overflow %q: %w", raw, err)
		}
	}

	mul := int64(1)
	for i := 0; i < scale; i++ {
		mul *= 10
	}

	var fracVal int64
	for i := 0; i < scale; i++ {
		fracVal *= 10
		if i < len(fracPart) {
			fracVal += int64(fracPart[i] - '0')
		}
	}
	if len(fracPart) > scale && fracPart[scale] >= '5' {
		fracVal++
	}

	total := new(big.Int).Mul(big.NewInt(whole), big.NewInt(mul))
	total.Add(total, big.NewInt(fracVal))
	if neg {
		total.Neg(total)
	}
	if !total.IsInt64() {
		return 0, fmt.Errorf("money amount %q overflows int64", raw)
	}
	return total.Int64(), nil
}

// CalcRatioBps computes numerator / denominator in integer basis points (10000 = 100.00%)
// using exact big.Int half-away-from-zero rounding.
func CalcRatioBps(numerator, denominator int64) (int64, bool) {
	if denominator <= 0 {
		return 0, false
	}
	neg := numerator < 0
	num := new(big.Int).Abs(big.NewInt(numerator))
	den := big.NewInt(denominator)

	scaled := new(big.Int).Mul(num, big.NewInt(10000))
	halfDen := new(big.Int).Rsh(den, 1)
	scaled.Add(scaled, halfDen)
	q := new(big.Int).Quo(scaled, den)
	if neg {
		q.Neg(q)
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// FormatBpsPercent formats integer basis points as percentage text, e.g. 8250 -> "82.50%".
func FormatBpsPercent(bps int64, valid bool) string {
	if !valid {
		return "N/A"
	}
	neg := bps < 0
	var abs uint64
	if neg {
		abs = uint64(-(bps + 1)) + 1
	} else {
		abs = uint64(bps)
	}
	whole := abs / 100
	frac := abs % 100
	if neg {
		return fmt.Sprintf("-%d.%02d%%", whole, frac)
	}
	return fmt.Sprintf("%d.%02d%%", whole, frac)
}

// FormatROIMultiple formats roi_bps (10000 = 1.00x) as a multiple string, e.g. 125000 -> "12.50x".
func FormatROIMultiple(roiBps int64, valid bool) string {
	if !valid {
		return "N/A"
	}
	neg := roiBps < 0
	var abs uint64
	if neg {
		abs = uint64(-(roiBps + 1)) + 1
	} else {
		abs = uint64(roiBps)
	}
	// Round bps to nearest 100 bps (0.01x).
	hundredths := (abs + 50) / 100
	whole := hundredths / 100
	frac := hundredths % 100
	if neg {
		return fmt.Sprintf("-%d.%02dx", whole, frac)
	}
	return fmt.Sprintf("%d.%02dx", whole, frac)
}

// FormatMinutesAsHours formats integer minutes as 2-decimal hours string using pure integer math, e.g. 90 -> "1.50".
func FormatMinutesAsHours(minutes int64) string {
	if minutes <= 0 {
		return "0.00"
	}
	v := new(big.Int).Mul(big.NewInt(minutes), big.NewInt(100))
	v.Add(v, big.NewInt(30))
	v.Quo(v, big.NewInt(60))
	h := v.Uint64()
	return fmt.Sprintf("%d.%02d", h/100, h%100)
}

// FormatDecimalCents formats integer cents as plain 2-decimal string, e.g. 123456 -> "1234.56".
func FormatDecimalCents(cents int64) string {
	neg := cents < 0
	var abs uint64
	if neg {
		abs = uint64(-(cents + 1)) + 1
	} else {
		abs = uint64(cents)
	}
	whole := abs / 100
	frac := abs % 100
	if neg {
		return fmt.Sprintf("-%d.%02d", whole, frac)
	}
	return fmt.Sprintf("%d.%02d", whole, frac)
}

// FormatDecimalMicro formats exact micro-units as decimal string with 2 decimals for cent-exact
// values or up to 4 decimals when sub-cent precision is present (e.g. 2500 -> "0.0025", 1500000 -> "1.50").
func FormatDecimalMicro(micro int64) string {
	neg := micro < 0
	var abs uint64
	if neg {
		abs = uint64(-(micro + 1)) + 1
	} else {
		abs = uint64(micro)
	}
	whole := abs / uint64(MicroUnitsPerMajor)
	rem := abs % uint64(MicroUnitsPerMajor)
	sign := ""
	if neg {
		sign = "-"
	}
	if rem%uint64(MicroUnitsPerCent) == 0 {
		return fmt.Sprintf("%s%d.%02d", sign, whole, rem/uint64(MicroUnitsPerCent))
	}
	frac := fmt.Sprintf("%06d", rem)
	frac = strings.TrimRight(frac, "0")
	if len(frac) < 2 {
		frac = frac + strings.Repeat("0", 2-len(frac))
	}
	return fmt.Sprintf("%s%d.%s", sign, whole, frac)
}

// FormatMoneyCents formats integer cents with currency symbol and thousands separators.
func FormatMoneyCents(cents int64, currency string) string {
	cur := normalizeCurrency(currency)
	neg := cents < 0
	var abs uint64
	if neg {
		abs = uint64(-(cents + 1)) + 1
	} else {
		abs = uint64(cents)
	}
	wholeStr := addThousandsSep(strconv.FormatUint(abs/100, 10))
	fracStr := fmt.Sprintf("%02d", abs%100)
	return formatWithCurrencySymbol(neg, wholeStr, fracStr, cur)
}

// FormatMoneyMicro formats exact micro-units with currency symbol.
// For non-zero amounts smaller than 1 cent, preserves sub-cent precision (up to 6 decimals trimmed).
func FormatMoneyMicro(micro int64, currency string) string {
	cur := normalizeCurrency(currency)
	neg := micro < 0
	var abs uint64
	if neg {
		abs = uint64(-(micro + 1)) + 1
	} else {
		abs = uint64(micro)
	}
	if abs > 0 && abs < uint64(MicroUnitsPerCent) {
		frac := strings.TrimRight(fmt.Sprintf("%06d", abs), "0")
		if len(frac) < 2 {
			frac = frac + strings.Repeat("0", 2-len(frac))
		}
		return formatWithCurrencySymbol(neg, "0", frac, cur)
	}
	return FormatMoneyCents(MicroToCents(micro), cur)
}

func formatWithCurrencySymbol(neg bool, wholeStr, fracStr, cur string) string {
	sign := ""
	if neg {
		sign = "-"
	}
	switch cur {
	case "CNY", "RMB":
		return fmt.Sprintf("%s¥%s.%s", sign, wholeStr, fracStr)
	case "USD":
		return fmt.Sprintf("%s$%s.%s", sign, wholeStr, fracStr)
	case "EUR":
		return fmt.Sprintf("%s€%s.%s", sign, wholeStr, fracStr)
	case "GBP":
		return fmt.Sprintf("%s£%s.%s", sign, wholeStr, fracStr)
	default:
		return fmt.Sprintf("%s%s.%s %s", sign, wholeStr, fracStr, cur)
	}
}

func addThousandsSep(digits string) string {
	n := len(digits)
	if n <= 3 {
		return digits
	}
	var b strings.Builder
	b.Grow(n + (n-1)/3)
	rem := n % 3
	if rem == 0 {
		rem = 3
	}
	b.WriteString(digits[:rem])
	for i := rem; i < n; i += 3 {
		b.WriteByte(',')
		b.WriteString(digits[i : i+3])
	}
	return b.String()
}

func normalizeCurrency(cur string) string {
	c := strings.ToUpper(strings.TrimSpace(cur))
	if c == "" {
		return "CNY"
	}
	return c
}

// ParsePeriodMonth validates YYYY-MM or returns fallback month from now.
func ParsePeriodMonth(raw string, now func() time.Time) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		n := time.Now().UTC()
		if now != nil {
			n = now().UTC()
		}
		return n.Format("2006-01"), nil
	}
	if len(s) != 7 || s[4] != '-' {
		return "", fmt.Errorf("invalid period_month %q: expected YYYY-MM", raw)
	}
	if _, err := time.Parse("2006-01", s); err != nil {
		return "", fmt.Errorf("invalid period_month %q: expected YYYY-MM", raw)
	}
	return s, nil
}

// ParseBudgetPeriodMonth validates YYYY-MM or "*" (recurring monthly default).
func ParseBudgetPeriodMonth(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "*" {
		return "*", nil
	}
	if len(s) != 7 || s[4] != '-' {
		return "", fmt.Errorf("invalid period_month %q: expected YYYY-MM or *", raw)
	}
	if _, err := time.Parse("2006-01", s); err != nil {
		return "", fmt.Errorf("invalid period_month %q: expected YYYY-MM or *", raw)
	}
	return s, nil
}

// ParseOccurredAt parses RFC3339 or YYYY-MM-DD timestamps into UTC time.
func ParseOccurredAt(raw string, now func() time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		if now != nil {
			return now().UTC(), nil
		}
		return time.Now().UTC(), nil
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid occurred_at %q: expected RFC3339 or YYYY-MM-DD", raw)
}

func scrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, sec := range secrets {
		s := strings.TrimSpace(sec)
		if s == "" {
			continue
		}
		out = strings.ReplaceAll(out, s, "[REDACTED]")
	}
	return out
}
