package mime

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"
)

// LookupCharset returns a pure-Go x/text Decoder for common global and CJK enterprise mail charsets.
// GB2312/GBK/CP936/MS936 are promoted to the GB18030 superset to prevent missing-glyph corruption.
func LookupCharset(name string) encoding.Encoding {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.Trim(n, `"'`)
	switch n {
	case "", "utf-8", "utf8", "us-ascii", "ascii", "ansi_x3.4-1968", "iso646-us":
		return nil // UTF-8 / ASCII passthrough
	case "gb18030", "gbk", "gb2312", "gb_2312-80", "csgb2312", "x-gbk", "cp936", "ms936", "windows-936", "chinese":
		return simplifiedchinese.GB18030
	case "hz-gb-2312", "hz":
		return simplifiedchinese.HZGB2312
	case "big5", "big-5", "big5-hkscs", "csbig5", "cp950", "x-x-big5":
		return traditionalchinese.Big5
	case "shift_jis", "shift-jis", "sjis", "xsjis", "x-sjis", "ms_kanji", "cp932", "windows-31j":
		return japanese.ShiftJIS
	case "iso-2022-jp", "csiso2022jp":
		return japanese.ISO2022JP
	case "euc-jp", "eucjp", "x-euc-jp":
		return japanese.EUCJP
	case "euc-kr", "euckr", "ks_c_5601-1987", "ksc5601", "cp949", "windows-949":
		return korean.EUCKR
	case "windows-1252", "cp1252", "latin1", "iso-8859-1", "iso_8859-1":
		return charmap.Windows1252
	case "iso-8859-2", "latin2":
		return charmap.ISO8859_2
	case "windows-1251", "cp1251":
		return charmap.Windows1251
	case "koi8-r":
		return charmap.KOI8R
	case "koi8-u":
		return charmap.KOI8U
	default:
		return nil
	}
}

// CharsetReader wraps r in a streaming UTF-8 decoder for charset.
func CharsetReader(charset string, r io.Reader) (io.Reader, error) {
	enc := LookupCharset(charset)
	if enc == nil {
		return r, nil
	}
	return transform.NewReader(r, enc.NewDecoder()), nil
}

// DecodeBytesToUTF8 converts raw bytes with an optional declared charset into clean UTF-8.
// When charset is empty or invalid UTF-8 is encountered, runs a deterministic fallback chain:
// UTF-8 -> GB18030 -> Big5 -> Shift-JIS -> Windows-1252.
func DecodeBytesToUTF8(charset string, raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if enc := LookupCharset(charset); enc != nil {
		if dec, err := enc.NewDecoder().Bytes(raw); err == nil {
			return string(dec)
		}
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	// Deterministic non-UTF8 fallback for undeclared legacy ERP/Foxmail/Outlook 8-bit bytes.
	if looksLikeGB18030(raw) {
		if dec, err := simplifiedchinese.GB18030.NewDecoder().Bytes(raw); err == nil && !bytes.ContainsRune(dec, '\uFFFD') {
			return string(dec)
		}
	}
	for _, enc := range []encoding.Encoding{
		simplifiedchinese.GB18030,
		traditionalchinese.Big5,
		japanese.ShiftJIS,
		charmap.Windows1252,
	} {
		if dec, err := enc.NewDecoder().Bytes(raw); err == nil && !bytes.ContainsRune(dec, '\uFFFD') {
			return string(dec)
		}
	}
	dec, _ := charmap.Windows1252.NewDecoder().Bytes(raw)
	return string(dec)
}

// looksLikeGB18030 checks whether non-ASCII bytes match valid GBK/GB18030 2-byte pairs.
func looksLikeGB18030(b []byte) bool {
	pairs := 0
	for i := 0; i < len(b); {
		if b[i] < 0x80 {
			i++
			continue
		}
		if i+1 >= len(b) {
			return false
		}
		lead, trail := b[i], b[i+1]
		if lead >= 0x81 && lead <= 0xFE && ((trail >= 0x40 && trail <= 0x7E) || (trail >= 0x80 && trail <= 0xFE)) {
			pairs++
			i += 2
			continue
		}
		return false
	}
	return pairs > 0
}

var reEncodedWord = regexp.MustCompile(`=\?([^?\s]+)\?([BbQq])\?([^?\s]*)\?=`)

type encodedWordToken struct {
	start   int
	end     int
	charset string
	enc     byte
	payload string
}

// DecodeHeader decodes RFC 2047 headers while repairing broken Foxmail/Outlook
// adjacent encoded-words that split multi-byte GBK/UTF-8 characters across word boundaries,
// as well as undeclared raw 8-bit CJK headers.
func DecodeHeader(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	matches := reEncodedWord.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return strings.TrimSpace(DecodeBytesToUTF8("", []byte(s)))
	}

	toks := make([]encodedWordToken, 0, len(matches))
	for _, m := range matches {
		toks = append(toks, encodedWordToken{
			start:   m[0],
			end:     m[1],
			charset: strings.ToLower(s[m[2]:m[3]]),
			enc:     byte(strings.ToUpper(s[m[4]:m[5]])[0]),
			payload: s[m[6]:m[7]],
		})
	}

	var out strings.Builder
	pos := 0
	for i := 0; i < len(toks); {
		t := toks[i]
		if t.start > pos {
			between := s[pos:t.start]
			// Per RFC 2047 §6.2, linear whitespace solely between two encoded-words is ignored.
			if !(i > 0 && strings.Trim(between, " \t\r\n") == "") {
				out.WriteString(DecodeBytesToUTF8("", []byte(between)))
			}
		}

		// Merge consecutive same-charset encoded-words separated only by whitespace
		// so split 2-byte GBK or 3-byte UTF-8 glyphs decode intact without U+FFFD!
		var mergedBytes bytes.Buffer
		cs := t.charset
		j := i
		for j < len(toks) {
			if j > i {
				gap := s[toks[j-1].end:toks[j].start]
				if strings.Trim(gap, " \t\r\n") != "" || toks[j].charset != cs {
					break
				}
			}
			chunk, err := decodeWordPayload(toks[j].enc, toks[j].payload)
			if err != nil {
				// Fallback to raw substring if corrupt.
				mergedBytes.WriteString(s[toks[j].start:toks[j].end])
			} else {
				mergedBytes.Write(chunk)
			}
			pos = toks[j].end
			j++
		}
		out.WriteString(DecodeBytesToUTF8(cs, mergedBytes.Bytes()))
		i = j
	}
	if pos < len(s) {
		out.WriteString(DecodeBytesToUTF8("", []byte(s[pos:])))
	}
	return strings.TrimSpace(out.String())
}

func decodeWordPayload(enc byte, payload string) ([]byte, error) {
	switch enc {
	case 'B':
		clean := strings.TrimRight(payload, "=")
		if b, err := base64.RawStdEncoding.DecodeString(clean); err == nil {
			return b, nil
		}
		return base64.StdEncoding.DecodeString(payload)
	case 'Q':
		// RFC 2047 Q-encoding treats '_' as ASCII space 0x20.
		replaced := strings.ReplaceAll(payload, "_", " ")
		return io.ReadAll(quotedprintable.NewReader(strings.NewReader(replaced)))
	default:
		return []byte(payload), nil
	}
}

// ExtractFilename extracts and sanitizes an attachment filename supporting both
// RFC 2231 continuations (filename*0*=utf-8''...; filename*1*=...) and legacy RFC 2047 parameters.
func ExtractFilename(contentDisposition, contentType string) string {
	var rawName string
	if disp := strings.TrimSpace(contentDisposition); disp != "" {
		rawName = extractParamFilename(disp, "filename")
	}
	if rawName == "" && strings.TrimSpace(contentType) != "" {
		rawName = extractParamFilename(contentType, "name")
	}
	return SanitizeFilename(rawName)
}

func extractParamFilename(headerVal, key string) string {
	_, params, err := mime.ParseMediaType(headerVal)
	if err == nil && len(params) > 0 {
		if v := strings.TrimSpace(params[key]); v != "" {
			return DecodeHeader(v)
		}
	}
	// Manual RFC 2231 fallback for headers Go's mime.ParseMediaType rejects (e.g. unquoted spaces or malformed continuations).
	type seg struct {
		idx     int
		encoded bool
		val     string
	}
	var segs []seg
	var fallback string
	for _, rawPart := range strings.Split(headerVal, ";") {
		part := strings.TrimSpace(rawPart)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.Trim(strings.TrimSpace(v), `"`)
		if k == key {
			fallback = v
			continue
		}
		if k == key+"*" {
			return decodeRFC2231Value(v)
		}
		if strings.HasPrefix(k, key+"*") {
			rest := strings.TrimPrefix(k, key+"*")
			encoded := strings.HasSuffix(rest, "*")
			rest = strings.TrimSuffix(rest, "*")
			if idx, convErr := strconv.Atoi(rest); convErr == nil {
				segs = append(segs, seg{idx: idx, encoded: encoded, val: v})
			}
		}
	}
	if len(segs) > 0 {
		sort.Slice(segs, func(i, j int) bool { return segs[i].idx < segs[j].idx })
		var sb strings.Builder
		var cs string
		for i, sg := range segs {
			v := sg.val
			if i == 0 && sg.encoded {
				if c, rest, ok := splitRFC2231Prefix(v); ok {
					cs = c
					v = rest
				}
			}
			if sg.encoded {
				if unesc, err := url.PathUnescape(v); err == nil {
					sb.WriteString(unesc)
					continue
				}
			}
			sb.WriteString(v)
		}
		if cs != "" {
			return DecodeBytesToUTF8(cs, []byte(sb.String()))
		}
		return DecodeHeader(sb.String())
	}
	return DecodeHeader(fallback)
}

func splitRFC2231Prefix(v string) (charset, rest string, ok bool) {
	first := strings.IndexByte(v, '\'')
	if first < 0 {
		return "", v, false
	}
	second := strings.IndexByte(v[first+1:], '\'')
	if second < 0 {
		return "", v, false
	}
	return v[:first], v[first+1+second+1:], true
}

func decodeRFC2231Value(v string) string {
	cs, rest, ok := splitRFC2231Prefix(v)
	if !ok {
		return DecodeHeader(v)
	}
	if unesc, err := url.PathUnescape(rest); err == nil {
		return DecodeBytesToUTF8(cs, []byte(unesc))
	}
	return DecodeBytesToUTF8(cs, []byte(rest))
}

// SanitizeFilename strips directory traversal sequences, control chars, and enforces <= 255 bytes.
func SanitizeFilename(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = filepath.Base(s)
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == ':' {
			b.WriteByte('_')
		} else {
			b.WriteRune(r)
		}
	}
	clean := strings.Trim(b.String(), ". ")
	if clean == "" || clean == "." || clean == ".." {
		return "attachment.bin"
	}
	if len(clean) > 255 {
		ext := filepath.Ext(clean)
		if len(ext) > 32 {
			ext = ""
		}
		maxStem := 255 - len(ext)
		stem := clean[:maxStem]
		for !utf8.ValidString(stem) && len(stem) > 0 {
			stem = stem[:len(stem)-1]
		}
		clean = stem + ext
	}
	return clean
}
