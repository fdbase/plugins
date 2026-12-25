package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// FlexCents parses an optional monetary amount in major currency units (string or json.Number)
// strictly into exact integer cents (int64) without binary float64 rounding drift.
// Example: "1234.56" -> 123456, "-88.5" -> -8850, "1,200" -> 120000.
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
	// Strip surrounding JSON quotes if string.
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

// ParseDecimalToCents converts a decimal money string (e.g. "1234.56", "-0.05", "¥1,234.50")
// into exact integer cents (int64) without using floating-point multiplication.
// If more than 2 fractional digits are supplied, it rounds half-away-from-zero.
func ParseDecimalToCents(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty money amount")
	}
	// Strip common currency symbols and thousands separators.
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

	// Reject scientific notation or non-decimal characters explicitly.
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

	var fracCents int64
	switch len(fracPart) {
	case 0:
		fracCents = 0
	case 1:
		fracCents = int64(fracPart[0]-'0') * 10
	default:
		fracCents = int64(fracPart[0]-'0')*10 + int64(fracPart[1]-'0')
		if len(fracPart) >= 3 && fracPart[2] >= '5' {
			fracCents++
		}
	}

	// Use big.Int to detect int64 overflow cleanly.
	total := new(big.Int).Mul(big.NewInt(whole), big.NewInt(100))
	total.Add(total, big.NewInt(fracCents))
	if neg {
		total.Neg(total)
	}
	if !total.IsInt64() {
		return 0, fmt.Errorf("money amount %q exceeds int64 cent range", raw)
	}
	return total.Int64(), nil
}

// resolveCents resolves an amount where caller may pass exact *_cents (int64)
// or a major-unit decimal alias (FlexCents). Explicit cents take precedence when provided.
func resolveCents(centsPtr *int64, major FlexCents) int64 {
	if centsPtr != nil {
		return *centsPtr
	}
	if major.Set {
		return major.Cents
	}
	return 0
}

// CalcRatioBps computes numerator / denominator in integer basis points (10000 = 100.00%)
// using exact big.Int half-away-from-zero rounding to avoid float drift and int64 overflow.
// Returns (bps, true) when denominator > 0, or (0, false) when denominator <= 0.
func CalcRatioBps(numerator, denominator int64) (int64, bool) {
	if denominator <= 0 {
		return 0, false
	}
	neg := numerator < 0
	num := new(big.Int).Abs(big.NewInt(numerator))
	den := big.NewInt(denominator)

	// scaled = |numerator| * 10000
	scaled := new(big.Int).Mul(num, big.NewInt(10000))
	// half-away-from-zero: (scaled + den/2) / den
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

// FormatBpsPercent formats integer basis points as a percentage string, e.g. 1525 -> "15.25%".
func FormatBpsPercent(bps int64, valid bool) string {
	if !valid {
		return "N/A"
	}
	neg := bps < 0
	abs := bps
	if neg {
		abs = -abs
	}
	whole := abs / 100
	frac := abs % 100
	if neg {
		return fmt.Sprintf("-%d.%02d%%", whole, frac)
	}
	return fmt.Sprintf("%d.%02d%%", whole, frac)
}

// FormatDecimalCents formats integer cents as a plain 2-decimal string without currency symbol,
// e.g. 123456 -> "1234.56", -50 -> "-0.50".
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

// FormatMoneyCents formats integer cents with currency symbol and thousands separators,
// e.g. (123456, "CNY") -> "¥1,234.56", (-50000, "USD") -> "-$500.00".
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

// ParseBusinessDate parses YYYY-MM-DD, YYYY/MM/DD, or RFC3339 timestamps into UTC midnight.
func ParseBusinessDate(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("empty date")
	}
	layouts := []string{
		"2006-01-02",
		"2006/01/02",
		time.RFC3339,
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			u := t.UTC()
			return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid date %q: expected YYYY-MM-DD", raw)
}

// ResolveAsOfDate parses raw or falls back to now() truncated to UTC midnight.
func ResolveAsOfDate(raw string, now func() time.Time) (time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		n := time.Now().UTC()
		if now != nil {
			n = now().UTC()
		}
		return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC), nil
	}
	return ParseBusinessDate(raw)
}

// DaysBetween returns whole calendar days (end - start). Positive when end is after start.
func DaysBetween(start, end time.Time) int {
	s := time.Date(start.UTC().Year(), start.UTC().Month(), start.UTC().Day(), 0, 0, 0, 0, time.UTC)
	e := time.Date(end.UTC().Year(), end.UTC().Month(), end.UTC().Day(), 0, 0, 0, 0, time.UTC)
	return int(e.Sub(s).Hours() / 24)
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
