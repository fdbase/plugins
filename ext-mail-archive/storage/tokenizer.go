package storage

import (
	"strings"
	"unicode"
)

const (
	// MaxPreTokenizedBytes caps Go-side pre-tokenized search text well below PG17's 1 MiB tsvector hard limit (ADR-0011).
	MaxPreTokenizedBytes = 512 << 10
)

// BuildSearchTokens generates a space-delimited pre-tokenized string suitable for
// PG17 native `to_tsvector('simple', $1)` with zero `pg_trgm` or external extension dependency.
//   - CJK Han/Hiragana/Katakana/Hangul sequences are emitted as overlapping 2-grams (plus unigrams for 1-char runs)
//   - ASCII words, order numbers (e.g., PO-2026-0088), email addresses, and domains are lowercased and preserved
//   - Output is strictly truncated below MaxPreTokenizedBytes (512 KiB) at a valid token boundary.
//   - NEVER pass BCC addresses into this function!
func BuildSearchTokens(parts ...string) string {
	var b strings.Builder
	b.Grow(4096)

	writeTok := func(tok string) bool {
		if tok == "" {
			return true
		}
		need := len(tok)
		if b.Len() > 0 {
			need++
		}
		if b.Len()+need > MaxPreTokenizedBytes {
			return false
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(tok)
		return true
	}

	var asciiBuf strings.Builder
	var cjkRun []rune

	flushASCII := func() bool {
		if asciiBuf.Len() == 0 {
			return true
		}
		raw := strings.ToLower(asciiBuf.String())
		asciiBuf.Reset()
		if !writeTok(raw) {
			return false
		}
		// Split compound tokens like email addresses or hyphenated PO codes into sub-tokens too.
		if strings.ContainsAny(raw, "@.-_/") {
			for _, sub := range strings.FieldsFunc(raw, func(r rune) bool {
				return r == '@' || r == '.' || r == '-' || r == '_' || r == '/'
			}) {
				if len(sub) >= 2 && sub != raw {
					if !writeTok(sub) {
						return false
					}
				}
			}
		}
		return true
	}

	flushCJK := func() bool {
		if len(cjkRun) == 0 {
			return true
		}
		if len(cjkRun) == 1 {
			ok := writeTok(string(cjkRun))
			cjkRun = cjkRun[:0]
			return ok
		}
		for i := 0; i < len(cjkRun)-1; i++ {
			if !writeTok(string(cjkRun[i : i+2])) {
				cjkRun = cjkRun[:0]
				return false
			}
		}
		cjkRun = cjkRun[:0]
		return true
	}

	for _, part := range parts {
		for _, r := range part {
			switch {
			case isCJK(r):
				if !flushASCII() {
					return b.String()
				}
				cjkRun = append(cjkRun, r)
			case isASCIITokenRune(r):
				if !flushCJK() {
					return b.String()
				}
				asciiBuf.WriteRune(unicode.ToLower(r))
			default:
				if !flushASCII() || !flushCJK() {
					return b.String()
				}
			}
		}
		if !flushASCII() || !flushCJK() {
			return b.String()
		}
	}
	return b.String()
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

func isASCIITokenRune(r rune) bool {
	if r > 0x7f {
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	}
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '@' || r == '.' || r == '-' || r == '_' || r == '/'
}
