package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

const bpsBase int64 = 10000

// FlexCents parses an optional monetary amount in major currency units (string or json.Number)
// strictly into exact integer cents (int64) with zero binary floating-point arithmetic.
// Example: "1234.56" -> 123456, "-88.5" -> -8850, "¥1,200" -> 120000.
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

// ParseDecimalToCents converts a decimal money string into exact int64 cents using big.Int.
// When more than 2 fractional digits are supplied, it rounds half-away-from-zero.
func ParseDecimalToCents(raw string) (int64, error) {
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

// resolveCents returns explicit *_cents when present, otherwise FlexCents major units, else 0.
func resolveCents(centsPtr *int64, major FlexCents) int64 {
	if centsPtr != nil {
		return *centsPtr
	}
	if major.Set {
		return major.Cents
	}
	return 0
}

// MulDivRound computes exact round(a * b / c) using big.Int with half-away-from-zero rounding.
// Returns (0, false) when c == 0 or the quotient overflows int64.
func MulDivRound(a, b, c int64) (int64, bool) {
	if c == 0 {
		return 0, false
	}
	prod := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	den := big.NewInt(c)
	if den.Sign() < 0 {
		prod.Neg(prod)
		den.Neg(den)
	}
	neg := prod.Sign() < 0
	if neg {
		prod.Neg(prod)
	}
	halfDen := new(big.Int).Rsh(den, 1)
	prod.Add(prod, halfDen)
	q := new(big.Int).Quo(prod, den)
	if neg {
		q.Neg(q)
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// MulDivCeilPositive computes exact ceil(a * b / c) for non-negative a, b and positive c.
func MulDivCeilPositive(a, b, c int64) (int64, bool) {
	if a <= 0 || b <= 0 || c <= 0 {
		return 0, c > 0 && a >= 0 && b >= 0
	}
	prod := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	den := big.NewInt(c)
	// ceil(prod / den) = (prod + den - 1) / den
	prod.Add(prod, new(big.Int).Sub(den, big.NewInt(1)))
	q := new(big.Int).Quo(prod, den)
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// ScaleByBps computes exact round(amount * factorBps / 10000).
func ScaleByBps(amount, factorBps int64) int64 {
	v, ok := MulDivRound(amount, factorBps, bpsBase)
	if !ok {
		return 0
	}
	return v
}

// ScaleByTwoBps computes exact round(amount * factor1Bps * factor2Bps / 100_000_000)
// in a single big.Int division to avoid intermediate rounding drift.
func ScaleByTwoBps(amount, factor1Bps, factor2Bps int64) int64 {
	if amount == 0 || factor1Bps == 0 || factor2Bps == 0 {
		return 0
	}
	prod := big.NewInt(amount)
	prod.Mul(prod, big.NewInt(factor1Bps))
	prod.Mul(prod, big.NewInt(factor2Bps))

	den := big.NewInt(bpsBase * bpsBase)
	neg := prod.Sign() < 0
	if neg {
		prod.Neg(prod)
	}
	halfDen := new(big.Int).Rsh(den, 1)
	prod.Add(prod, halfDen)
	q := new(big.Int).Quo(prod, den)
	if neg {
		q.Neg(q)
	}
	if !q.IsInt64() {
		return 0
	}
	return q.Int64()
}

// CalcRatioBps computes numerator / denominator in integer basis points (10000 = 100.00%)
// using exact big.Int half-away-from-zero rounding.
func CalcRatioBps(numerator, denominator int64) (int64, bool) {
	if denominator <= 0 {
		return 0, false
	}
	return MulDivRound(numerator, bpsBase, denominator)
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

// FormatSignedBps formats integer basis points with an explicit +/- sign, e.g. +500 -> "+5.00%".
func FormatSignedBps(bps int64) string {
	if bps > 0 {
		return "+" + FormatBpsPercent(bps, true)
	}
	return FormatBpsPercent(bps, true)
}

// FormatDecimalCents formats integer cents as a plain 2-decimal string without currency symbol.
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

// FormatSignedMoneyCents formats integer cents with an explicit "+" for positive values.
func FormatSignedMoneyCents(cents int64, currency string) string {
	if cents > 0 {
		return "+" + FormatMoneyCents(cents, currency)
	}
	return FormatMoneyCents(cents, currency)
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

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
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
