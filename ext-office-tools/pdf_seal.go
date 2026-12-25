package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	SealSchemaV1             = "fdb.seal/v1"
	SealAlgorithmEd25519     = "Ed25519-SHA256"
	WatermarkAlgorithmHMAC   = "HMAC-SHA256"
	WatermarkAlgorithmSHA256 = "SHA-256"
	maxWatermarkPages        = 256
)

var (
	// ErrInvalidPDF signals a payload that does not satisfy ISO 32000 PDF structural checks.
	ErrInvalidPDF = errors.New("invalid PDF document")
	// ErrSealTampered signals a failed Ed25519 cryptographic seal or digest check.
	ErrSealTampered = errors.New("document seal verification failed")

	rePDFObjHeader     = regexp.MustCompile(`(?m)(?:^|\r|\n)(\d+)\s+(\d+)\s+obj\b`)
	rePDFRootRef       = regexp.MustCompile(`/Root\s+(\d+)\s+(\d+)\s+R\b`)
	rePDFInfoRef       = regexp.MustCompile(`/Info\s+(\d+)\s+(\d+)\s+R\b`)
	rePDFSize          = regexp.MustCompile(`/Size\s+(\d+)\b`)
	rePDFPageType      = regexp.MustCompile(`/Type\s*/Page\b`)
	rePDFPagesType     = regexp.MustCompile(`/Type\s*/Pages\b`)
	rePDFContentsRef   = regexp.MustCompile(`/Contents\s+(\d+\s+\d+\s+R)`)
	rePDFContentsArr   = regexp.MustCompile(`/Contents\s*\[([^\]]*)\]`)
	rePDFResourcesRef  = regexp.MustCompile(`/Resources\s+(\d+)\s+(\d+)\s+R\b`)
	rePDFByteRange     = regexp.MustCompile(`/ByteRange\s*\[\s*0\s+(\d+)\s*\]`)
	rePDFDictStringVal = func(key string) *regexp.Regexp {
		return regexp.MustCompile(`/` + regexp.QuoteMeta(key) + `\s*\(([^()]*)\)`)
	}
)

// --- PDF Blind & Visible Watermarking (Pure Go ISO 32000 Incremental Update) ---

// PDFBlindWatermarkPayload holds the deterministic enterprise attribution metadata embedded inside a PDF.
type PDFBlindWatermarkPayload struct {
	TenantID     string `json:"tenant_id,omitempty"`
	UserID       string `json:"user_id,omitempty"`
	DocumentID   string `json:"document_id,omitempty"`
	Label        string `json:"label,omitempty"`
	SourceSHA256 string `json:"source_sha256"`
	IssuedAt     string `json:"issued_at"`
}

// PDFBlindWatermarkRecord represents an extracted /FDBaseWatermark object from a PDF.
type PDFBlindWatermarkRecord struct {
	Version      string                   `json:"version"`
	Algorithm    string                   `json:"algorithm"`
	Fingerprint  string                   `json:"fingerprint"`
	Payload      PDFBlindWatermarkPayload `json:"payload"`
	SourceSHA256 string                   `json:"source_sha256"`
	IssuedAt     string                   `json:"issued_at"`
	KeyedHMAC    bool                     `json:"keyed_hmac"`
	Verified     bool                     `json:"verified"`
	ObjectNumber int                      `json:"object_number,omitempty"`
}

// PDFWatermarkRequest defines parameters for office.watermark_pdf.
type PDFWatermarkRequest struct {
	VisibleText string `json:"visible_text,omitempty"`
	TenantID    string `json:"tenant_id,omitempty"`
	UserID      string `json:"user_id,omitempty"`
	DocumentID  string `json:"document_id,omitempty"`
	Label       string `json:"label,omitempty"`
	Secret      string `json:"secret,omitempty"` // Optional HMAC secret (never echoed in output)
	IssuedAt    string `json:"issued_at,omitempty"`
}

// PDFWatermarkResult summarizes the ISO 32000 incremental update watermarking output.
type PDFWatermarkResult struct {
	PDFBytes          []byte                   `json:"-"`
	SourceSHA256      string                   `json:"source_sha256"`
	OutputSHA256      string                   `json:"output_sha256"`
	OriginalSizeBytes int                      `json:"original_size_bytes"`
	OutputSizeBytes   int                      `json:"output_size_bytes"`
	OriginalPreserved bool                     `json:"original_preserved"`
	VisibleApplied    bool                     `json:"visible_applied"`
	PagesWatermarked  int                      `json:"pages_watermarked"`
	VisibleNote       string                   `json:"visible_note,omitempty"`
	BlindWatermark    *PDFBlindWatermarkRecord `json:"blind_watermark"`
}

// --- Ed25519 Tamper-Evident Document Sealing & Verification ---

// DocumentSealPayload is the canonical signed metadata payload in .fdbseal.json.
type DocumentSealPayload struct {
	Schema                    string `json:"schema"`
	Algorithm                 string `json:"algorithm"`
	KeyID                     string `json:"key_id"`
	Signer                    string `json:"signer,omitempty"`
	Reason                    string `json:"reason,omitempty"`
	Filename                  string `json:"filename,omitempty"`
	MimeType                  string `json:"mime_type,omitempty"`
	DocumentSHA256            string `json:"document_sha256"`
	DocumentSizeBytes         int64  `json:"document_size_bytes"`
	SignedAt                  string `json:"signed_at"`
	Nonce                     string `json:"nonce"`
	BlindWatermarkFingerprint string `json:"blind_watermark_fingerprint,omitempty"`
}

// DocumentSealEnvelope is the standalone verifiable .fdbseal.json credential.
type DocumentSealEnvelope struct {
	Schema          string              `json:"schema"`
	Algorithm       string              `json:"algorithm"`
	Payload         DocumentSealPayload `json:"payload"`
	PayloadSHA256   string              `json:"payload_sha256"`
	PublicKeyBase64 string              `json:"public_key_base64"`
	SignatureBase64 string              `json:"signature_base64"`
}

// SignDocumentRequest defines parameters for office.sign_document.
type SignDocumentRequest struct {
	Filename         string `json:"filename,omitempty"`
	MimeType         string `json:"mime_type,omitempty"`
	Signer           string `json:"signer,omitempty"`
	Reason           string `json:"reason,omitempty"`
	PrivateKeyBase64 string `json:"private_key_base64,omitempty"` // Optional 32B seed or 64B Ed25519 private key
	EmbedInPDF       bool   `json:"embed_in_pdf,omitempty"`
	SignedAt         string `json:"signed_at,omitempty"`
}

// SignDocumentResult holds the generated .fdbseal.json credential and optional embedded sealed PDF.
type SignDocumentResult struct {
	Envelope            *DocumentSealEnvelope `json:"seal"`
	SealJSON            []byte                `json:"-"`
	SealFilename        string                `json:"seal_filename"`
	KeyID               string                `json:"key_id"`
	PublicKeyBase64     string                `json:"public_key_base64"`
	EphemeralKey        bool                  `json:"ephemeral_key"`
	EmbeddedInPDF       bool                  `json:"embedded_in_pdf"`
	EmbeddedPDFBytes    []byte                `json:"-"`
	EmbeddedPDFSHA256   string                `json:"embedded_pdf_sha256,omitempty"`
	EmbeddedPDFSize     int                   `json:"embedded_pdf_size_bytes,omitempty"`
	OriginalSizeBytes   int                   `json:"original_size_bytes"`
	OriginalSHA256      string                `json:"original_sha256"`
	OriginalPreserved   bool                  `json:"original_preserved,omitempty"`
	EmbeddedByteRangeTo int                   `json:"embedded_byte_range_end,omitempty"`
}

// VerifyDocumentRequest defines parameters for office.verify_document.
type VerifyDocumentRequest struct {
	SealJSON                []byte                `json:"-"`
	Seal                    *DocumentSealEnvelope `json:"seal,omitempty"`
	ExpectedPublicKeyBase64 string                `json:"expected_public_key_base64,omitempty"`
	WatermarkSecret         string                `json:"watermark_secret,omitempty"`
}

// VerifyDocumentResult reports cryptographic seal verification and optional blind watermark status.
type VerifyDocumentResult struct {
	Valid             bool                     `json:"valid"`
	Mode              string                   `json:"mode"` // "detached_seal" | "embedded_pdf_seal" | "none"
	KeyID             string                   `json:"key_id,omitempty"`
	Signer            string                   `json:"signer,omitempty"`
	Reason            string                   `json:"reason,omitempty"`
	SignedAt          string                   `json:"signed_at,omitempty"`
	PublicKeyBase64   string                   `json:"public_key_base64,omitempty"`
	ExpectedSHA256    string                   `json:"expected_sha256,omitempty"`
	ActualSHA256      string                   `json:"actual_sha256,omitempty"`
	SizeMatch         bool                     `json:"size_match"`
	HashMatch         bool                     `json:"hash_match"`
	SignatureValid    bool                     `json:"signature_valid"`
	PublicKeyMatch    bool                     `json:"public_key_match"`
	IncrementalIntact bool                     `json:"incremental_intact,omitempty"`
	BlindWatermark    *PDFBlindWatermarkRecord `json:"blind_watermark,omitempty"`
	Errors            []string                 `json:"errors,omitempty"`
}

// pdfTrailerInfo captures minimal ISO 32000 trailer state needed for lossless incremental updates.
type pdfTrailerInfo struct {
	prevXref   int64
	rootRef    string
	infoRef    string
	nextObjNum int
}

type pdfObjectDef struct {
	num  int
	body []byte
}

// ValidatePDFStructure performs lightweight ISO 32000 structural validation on raw PDF bytes.
func ValidatePDFStructure(pdfBytes []byte) error {
	if len(pdfBytes) < 32 || !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		return fmt.Errorf("%w: missing %%PDF- header", ErrInvalidPDF)
	}
	if _, err := parsePDFTrailerInfo(pdfBytes); err != nil {
		return err
	}
	return nil
}

func parsePDFTrailerInfo(pdfBytes []byte) (*pdfTrailerInfo, error) {
	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		return nil, fmt.Errorf("%w: missing %%PDF- header", ErrInvalidPDF)
	}
	eofIdx := bytes.LastIndex(pdfBytes, []byte("%%EOF"))
	if eofIdx < 0 {
		return nil, fmt.Errorf("%w: missing %%%%EOF marker", ErrInvalidPDF)
	}
	sxIdx := bytes.LastIndex(pdfBytes[:eofIdx], []byte("startxref"))
	if sxIdx < 0 {
		return nil, fmt.Errorf("%w: missing startxref table pointer", ErrInvalidPDF)
	}
	afterSX := bytes.TrimSpace(pdfBytes[sxIdx+len("startxref") : eofIdx])
	fields := bytes.Fields(afterSX)
	if len(fields) == 0 {
		return nil, fmt.Errorf("%w: empty startxref offset", ErrInvalidPDF)
	}
	prevXref, err := strconv.ParseInt(string(fields[0]), 10, 64)
	if err != nil || prevXref <= 0 || prevXref >= int64(len(pdfBytes)) {
		return nil, fmt.Errorf("%w: invalid startxref offset %q", ErrInvalidPDF, string(fields[0]))
	}

	// Scan last trailer or XRef stream dictionary for /Root, /Info, /Size.
	var rootRef, infoRef string
	var declaredSize int

	searchArea := pdfBytes[:sxIdx]
	if trIdx := bytes.LastIndex(searchArea, []byte("trailer")); trIdx >= 0 {
		trSlice := searchArea[trIdx:]
		if m := rePDFRootRef.FindSubmatch(trSlice); len(m) == 3 {
			rootRef = string(m[1]) + " " + string(m[2]) + " R"
		}
		if m := rePDFInfoRef.FindSubmatch(trSlice); len(m) == 3 {
			infoRef = string(m[1]) + " " + string(m[2]) + " R"
		}
		if m := rePDFSize.FindSubmatch(trSlice); len(m) == 2 {
			declaredSize, _ = strconv.Atoi(string(m[1]))
		}
	}
	// Fallback for PDF 1.5+ cross-reference streams where /Root & /Size live in the XRef stream dict.
	if rootRef == "" {
		matches := rePDFRootRef.FindAllSubmatch(pdfBytes, -1)
		if len(matches) > 0 {
			last := matches[len(matches)-1]
			rootRef = string(last[1]) + " " + string(last[2]) + " R"
		}
	}
	if infoRef == "" {
		matches := rePDFInfoRef.FindAllSubmatch(pdfBytes, -1)
		if len(matches) > 0 {
			last := matches[len(matches)-1]
			infoRef = string(last[1]) + " " + string(last[2]) + " R"
		}
	}
	if declaredSize == 0 {
		matches := rePDFSize.FindAllSubmatch(pdfBytes, -1)
		for _, m := range matches {
			if n, err := strconv.Atoi(string(m[1])); err == nil && n > declaredSize {
				declaredSize = n
			}
		}
	}
	if rootRef == "" {
		return nil, fmt.Errorf("%w: missing /Root catalog reference", ErrInvalidPDF)
	}

	maxObj := 0
	for _, m := range rePDFObjHeader.FindAllSubmatch(pdfBytes, -1) {
		if n, err := strconv.Atoi(string(m[1])); err == nil && n > maxObj {
			maxObj = n
		}
	}
	nextObj := maxObj + 1
	if declaredSize > nextObj {
		nextObj = declaredSize
	}
	if nextObj < 2 {
		nextObj = 2
	}

	return &pdfTrailerInfo{
		prevXref:   prevXref,
		rootRef:    rootRef,
		infoRef:    infoRef,
		nextObjNum: nextObj,
	}, nil
}

// appendPDFIncrementalUpdate appends an exact ISO 32000 §7.5.6 incremental update to origPDF
// without altering a single byte of origPDF.
func appendPDFIncrementalUpdate(origPDF []byte, info *pdfTrailerInfo, objects []pdfObjectDef, extraTrailerEntries map[string]string) []byte {
	var out bytes.Buffer
	out.Grow(len(origPDF) + 2048)
	out.Write(origPDF)
	if len(origPDF) > 0 && origPDF[len(origPDF)-1] != '\n' {
		out.WriteByte('\n')
	}

	// Sort objects by object number for deterministic xref subsections.
	sorted := make([]pdfObjectDef, len(objects))
	copy(sorted, objects)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].num < sorted[j].num })

	offsets := make(map[int]int, len(sorted))
	maxNum := info.nextObjNum - 1
	for _, obj := range sorted {
		offsets[obj.num] = out.Len()
		if obj.num > maxNum {
			maxNum = obj.num
		}
		fmt.Fprintf(&out, "%d 0 obj\n", obj.num)
		out.Write(obj.body)
		if len(obj.body) == 0 || obj.body[len(obj.body)-1] != '\n' {
			out.WriteByte('\n')
		}
		out.WriteString("endobj\n")
	}

	newSize := maxNum + 1
	if info.nextObjNum > newSize {
		newSize = info.nextObjNum
	}

	xrefOffset := out.Len()
	out.WriteString("xref\n")
	// Emit contiguous subsections per ISO 32000 §7.5.4 (each entry strictly 20 bytes: 10d + " " + 5d + " n \n").
	for i := 0; i < len(sorted); {
		start := sorted[i].num
		j := i + 1
		for j < len(sorted) && sorted[j].num == sorted[j-1].num+1 {
			j++
		}
		fmt.Fprintf(&out, "%d %d\n", start, j-i)
		for k := i; k < j; k++ {
			fmt.Fprintf(&out, "%010d 00000 n \n", offsets[sorted[k].num])
		}
		i = j
	}

	// Trailer dictionary (deterministic key order)
	out.WriteString("trailer\n<<\n")
	fmt.Fprintf(&out, "  /Size %d\n", newSize)
	fmt.Fprintf(&out, "  /Root %s\n", info.rootRef)
	if info.infoRef != "" {
		fmt.Fprintf(&out, "  /Info %s\n", info.infoRef)
	}
	fmt.Fprintf(&out, "  /Prev %d\n", info.prevXref)
	if len(extraTrailerEntries) > 0 {
		keys := make([]string, 0, len(extraTrailerEntries))
		for k := range extraTrailerEntries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&out, "  /%s %s\n", k, extraTrailerEntries[k])
		}
	}
	out.WriteString(">>\n")
	fmt.Fprintf(&out, "startxref\n%d\n%%%%EOF\n", xrefOffset)
	return out.Bytes()
}

// WatermarkPDF applies a deterministic blind watermark fingerprint (/FDBaseWatermark) and an
// optional visible diagonal watermark overlay using pure-Go ISO 32000 Incremental Update,
// preserving every byte of the original PDF untouched.
func WatermarkPDF(pdfBytes []byte, req PDFWatermarkRequest) (*PDFWatermarkResult, error) {
	info, err := parsePDFTrailerInfo(pdfBytes)
	if err != nil {
		return nil, err
	}

	srcHash := sha256Hex(pdfBytes)
	issuedAt := strings.TrimSpace(req.IssuedAt)
	if issuedAt == "" {
		issuedAt = time.Now().UTC().Format(time.RFC3339)
	}

	payload := PDFBlindWatermarkPayload{
		TenantID:     strings.TrimSpace(req.TenantID),
		UserID:       strings.TrimSpace(req.UserID),
		DocumentID:   strings.TrimSpace(req.DocumentID),
		Label:        strings.TrimSpace(req.Label),
		SourceSHA256: srcHash,
		IssuedAt:     issuedAt,
	}
	if payload.Label == "" {
		payload.Label = "FDBASE-CONFIDENTIAL"
	}

	fp, alg, keyed, payloadB64, err := computeBlindWatermarkFingerprint(payload, req.Secret)
	if err != nil {
		return nil, err
	}

	nextNum := info.nextObjNum
	var objects []pdfObjectDef

	// Optional visible watermark overlay on classic uncompressed /Page objects.
	visibleApplied := false
	pagesWatermarked := 0
	visibleNote := ""
	visibleText := strings.TrimSpace(req.VisibleText)
	if visibleText != "" {
		pageObjs, fontObjNum, streamObjNum, updatedCount := buildVisibleWatermarkObjects(pdfBytes, visibleText, &nextNum)
		if updatedCount > 0 {
			objects = append(objects, pageObjs...)
			visibleApplied = true
			pagesWatermarked = updatedCount
			_ = fontObjNum
			_ = streamObjNum
		} else {
			visibleNote = "no direct uncompressed /Page objects found (e.g. ObjStm-compressed PDF); blind watermark applied losslessly without modifying original bytes"
		}
	}

	wmObjNum := nextNum
	nextNum++
	wmBody := fmt.Sprintf(
		"<< /Type /FDBaseWatermark /Version (1.0) /Algorithm (%s) /Fingerprint (%s) /Payload (%s) /SourceSHA256 (%s) /IssuedAt (%s) >>",
		escapePDFStringLiteral(alg),
		escapePDFStringLiteral(fp),
		escapePDFStringLiteral(payloadB64),
		escapePDFStringLiteral(srcHash),
		escapePDFStringLiteral(issuedAt),
	)
	objects = append(objects, pdfObjectDef{num: wmObjNum, body: []byte(wmBody)})

	outPDF := appendPDFIncrementalUpdate(pdfBytes, info, objects, map[string]string{
		"FDBaseWatermark": fmt.Sprintf("%d 0 R", wmObjNum),
	})

	return &PDFWatermarkResult{
		PDFBytes:          outPDF,
		SourceSHA256:      srcHash,
		OutputSHA256:      sha256Hex(outPDF),
		OriginalSizeBytes: len(pdfBytes),
		OutputSizeBytes:   len(outPDF),
		OriginalPreserved: bytes.HasPrefix(outPDF, pdfBytes),
		VisibleApplied:    visibleApplied,
		PagesWatermarked:  pagesWatermarked,
		VisibleNote:       visibleNote,
		BlindWatermark: &PDFBlindWatermarkRecord{
			Version:      "1.0",
			Algorithm:    alg,
			Fingerprint:  fp,
			Payload:      payload,
			SourceSHA256: srcHash,
			IssuedAt:     issuedAt,
			KeyedHMAC:    keyed,
			Verified:     true,
			ObjectNumber: wmObjNum,
		},
	}, nil
}

func computeBlindWatermarkFingerprint(payload PDFBlindWatermarkPayload, secret string) (fp, alg string, keyed bool, payloadB64 string, err error) {
	canonical, err := json.Marshal(payload)
	if err != nil {
		return "", "", false, "", fmt.Errorf("marshal blind watermark payload: %w", err)
	}
	payloadB64 = base64.RawURLEncoding.EncodeToString(canonical)
	if strings.TrimSpace(secret) != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(canonical)
		return hex.EncodeToString(mac.Sum(nil)), WatermarkAlgorithmHMAC, true, payloadB64, nil
	}
	h := sha256.New()
	_, _ = h.Write([]byte("fdbase.watermark.v1:"))
	_, _ = h.Write(canonical)
	return hex.EncodeToString(h.Sum(nil)), WatermarkAlgorithmSHA256, false, payloadB64, nil
}

// ExtractPDFBlindWatermark locates and verifies the latest /FDBaseWatermark incremental object.
func ExtractPDFBlindWatermark(pdfBytes []byte, secret string) (*PDFBlindWatermarkRecord, error) {
	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		return nil, fmt.Errorf("%w: missing %%PDF- header", ErrInvalidPDF)
	}
	objs := parseIndirectObjects(pdfBytes)
	var latest *parsedPDFObj
	for i := range objs {
		if bytes.Contains(objs[i].body, []byte("/Type /FDBaseWatermark")) {
			latest = &objs[i]
		}
	}
	if latest == nil {
		return nil, errors.New("no /FDBaseWatermark object found in PDF")
	}

	version := extractPDFDictString(latest.body, "Version")
	alg := extractPDFDictString(latest.body, "Algorithm")
	fp := extractPDFDictString(latest.body, "Fingerprint")
	payloadB64 := extractPDFDictString(latest.body, "Payload")
	srcHash := extractPDFDictString(latest.body, "SourceSHA256")
	issuedAt := extractPDFDictString(latest.body, "IssuedAt")
	if fp == "" || payloadB64 == "" {
		return nil, errors.New("malformed /FDBaseWatermark dictionary")
	}

	decoded, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, fmt.Errorf("invalid blind watermark payload base64: %w", err)
	}
	var payload PDFBlindWatermarkPayload
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return nil, fmt.Errorf("invalid blind watermark payload json: %w", err)
	}

	keyed := alg == WatermarkAlgorithmHMAC
	verified := false
	if keyed {
		if strings.TrimSpace(secret) != "" {
			expectedFP, _, _, _, err := computeBlindWatermarkFingerprint(payload, secret)
			if err == nil && subtle.ConstantTimeCompare([]byte(expectedFP), []byte(fp)) == 1 {
				verified = true
			}
		}
	} else {
		expectedFP, _, _, _, err := computeBlindWatermarkFingerprint(payload, "")
		if err == nil && subtle.ConstantTimeCompare([]byte(expectedFP), []byte(fp)) == 1 {
			verified = true
		}
	}

	return &PDFBlindWatermarkRecord{
		Version:      version,
		Algorithm:    alg,
		Fingerprint:  fp,
		Payload:      payload,
		SourceSHA256: srcHash,
		IssuedAt:     issuedAt,
		KeyedHMAC:    keyed,
		Verified:     verified,
		ObjectNumber: latest.num,
	}, nil
}

type parsedPDFObj struct {
	num  int
	gen  int
	body []byte
}

func parseIndirectObjects(pdfBytes []byte) []parsedPDFObj {
	locs := rePDFObjHeader.FindAllSubmatchIndex(pdfBytes, -1)
	if len(locs) == 0 {
		return nil
	}
	out := make([]parsedPDFObj, 0, len(locs))
	for _, loc := range locs {
		num, err1 := strconv.Atoi(string(pdfBytes[loc[2]:loc[3]]))
		gen, err2 := strconv.Atoi(string(pdfBytes[loc[4]:loc[5]]))
		if err1 != nil || err2 != nil {
			continue
		}
		start := loc[1]
		endRel := bytes.Index(pdfBytes[start:], []byte("endobj"))
		if endRel < 0 {
			continue
		}
		out = append(out, parsedPDFObj{
			num:  num,
			gen:  gen,
			body: bytes.TrimSpace(pdfBytes[start : start+endRel]),
		})
	}
	return out
}

func buildVisibleWatermarkObjects(pdfBytes []byte, visibleText string, nextNum *int) ([]pdfObjectDef, int, int, int) {
	allObjs := parseIndirectObjects(pdfBytes)
	// Keep latest definition per object number.
	latestByNum := make(map[int]parsedPDFObj, len(allObjs))
	order := make([]int, 0, len(allObjs))
	for _, o := range allObjs {
		if _, seen := latestByNum[o.num]; !seen {
			order = append(order, o.num)
		}
		latestByNum[o.num] = o
	}

	var pageObjs []parsedPDFObj
	for _, num := range order {
		o := latestByNum[num]
		if o.gen != 0 {
			continue
		}
		if bytes.Contains(o.body, []byte("stream")) {
			continue
		}
		if rePDFPageType.Match(o.body) && !rePDFPagesType.Match(o.body) {
			pageObjs = append(pageObjs, o)
			if len(pageObjs) >= maxWatermarkPages {
				break
			}
		}
	}
	if len(pageObjs) == 0 {
		return nil, 0, 0, 0
	}

	fontNum := *nextNum
	*nextNum++
	streamNum := *nextNum
	*nextNum++

	asciiStamp := sanitizePDFVisibleWatermarkASCII(visibleText)
	streamContent := fmt.Sprintf(
		"q\n0.84 0.84 0.84 rg\nBT\n/FDBWMFont 26 Tf\n0.707 0.707 -0.707 0.707 120 260 Tm\n(%s) Tj\nET\nQ\n",
		escapePDFStringLiteral(asciiStamp),
	)
	streamObjBody := fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(streamContent), streamContent)

	defs := []pdfObjectDef{
		{num: fontNum, body: []byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")},
		{num: streamNum, body: []byte(streamObjBody)},
	}

	updatedPages := 0
	updatedResources := make(map[int]bool)

	for _, pg := range pageObjs {
		updatedPageBody, resObjUpdate, ok := injectWatermarkIntoPageDict(pg.body, fontNum, streamNum, latestByNum, updatedResources)
		if !ok {
			continue
		}
		defs = append(defs, pdfObjectDef{num: pg.num, body: updatedPageBody})
		if resObjUpdate != nil {
			defs = append(defs, *resObjUpdate)
		}
		updatedPages++
	}

	if updatedPages == 0 {
		return nil, 0, 0, 0
	}
	return defs, fontNum, streamNum, updatedPages
}

func injectWatermarkIntoPageDict(pageBody []byte, fontNum, streamNum int, allObjs map[int]parsedPDFObj, updatedRes map[int]bool) ([]byte, *pdfObjectDef, bool) {
	trimmed := bytes.TrimSpace(pageBody)
	if !bytes.HasPrefix(trimmed, []byte("<<")) || !bytes.HasSuffix(trimmed, []byte(">>")) {
		return nil, nil, false
	}

	streamRef := fmt.Sprintf("%d 0 R", streamNum)
	fontEntry := fmt.Sprintf("/FDBWMFont %d 0 R", fontNum)

	// 1. Update /Contents to append our watermark overlay stream.
	var updated []byte
	switch {
	case rePDFContentsArr.Match(trimmed):
		updated = rePDFContentsArr.ReplaceAllFunc(trimmed, func(m []byte) []byte {
			sub := rePDFContentsArr.FindSubmatch(m)
			inner := strings.TrimSpace(string(sub[1]))
			if inner == "" {
				return []byte(fmt.Sprintf("/Contents [ %s ]", streamRef))
			}
			return []byte(fmt.Sprintf("/Contents [ %s %s ]", inner, streamRef))
		})
	case rePDFContentsRef.Match(trimmed):
		updated = rePDFContentsRef.ReplaceAllFunc(trimmed, func(m []byte) []byte {
			sub := rePDFContentsRef.FindSubmatch(m)
			return []byte(fmt.Sprintf("/Contents [ %s %s ]", string(sub[1]), streamRef))
		})
	default:
		// Insert /Contents before closing >>
		updated = append([]byte{}, trimmed[:len(trimmed)-2]...)
		updated = append(updated, []byte(fmt.Sprintf(" /Contents %s >>", streamRef))...)
	}

	// 2. Ensure /FDBWMFont is declared in /Resources -> /Font.
	var resUpdate *pdfObjectDef
	if m := rePDFResourcesRef.FindSubmatch(updated); len(m) == 3 {
		resNum, _ := strconv.Atoi(string(m[1]))
		if resObj, exists := allObjs[resNum]; exists && !bytes.Contains(resObj.body, []byte("stream")) {
			if !updatedRes[resNum] {
				newResBody, ok := injectFontIntoResourcesDict(resObj.body, fontEntry)
				if !ok {
					return nil, nil, false
				}
				updatedRes[resNum] = true
				resUpdate = &pdfObjectDef{num: resNum, body: newResBody}
			}
		} else {
			return nil, nil, false
		}
	} else if bytes.Contains(updated, []byte("/Resources")) {
		newPage, ok := injectFontIntoInlineResources(updated, fontEntry)
		if !ok {
			return nil, nil, false
		}
		updated = newPage
	} else {
		// No /Resources in page dict; add inline /Resources.
		updated = append([]byte{}, updated[:len(updated)-2]...)
		updated = append(updated, []byte(fmt.Sprintf(" /Resources << /Font << %s >> >> >>", fontEntry))...)
	}

	return updated, resUpdate, true
}

func injectFontIntoResourcesDict(resBody []byte, fontEntry string) ([]byte, bool) {
	trimmed := bytes.TrimSpace(resBody)
	if !bytes.HasPrefix(trimmed, []byte("<<")) || !bytes.HasSuffix(trimmed, []byte(">>")) {
		return nil, false
	}
	if bytes.Contains(trimmed, []byte("/FDBWMFont")) {
		return trimmed, true
	}
	if idx := bytes.Index(trimmed, []byte("/Font")); idx >= 0 {
		dictStart := bytes.Index(trimmed[idx:], []byte("<<"))
		if dictStart >= 0 {
			pos := idx + dictStart + 2
			out := make([]byte, 0, len(trimmed)+len(fontEntry)+2)
			out = append(out, trimmed[:pos]...)
			out = append(out, ' ')
			out = append(out, []byte(fontEntry)...)
			out = append(out, ' ')
			out = append(out, trimmed[pos:]...)
			return out, true
		}
		return nil, false
	}
	out := make([]byte, 0, len(trimmed)+len(fontEntry)+16)
	out = append(out, trimmed[:len(trimmed)-2]...)
	out = append(out, []byte(fmt.Sprintf(" /Font << %s >> >>", fontEntry))...)
	return out, true
}

func injectFontIntoInlineResources(pageDict []byte, fontEntry string) ([]byte, bool) {
	if bytes.Contains(pageDict, []byte("/FDBWMFont")) {
		return pageDict, true
	}
	resIdx := bytes.Index(pageDict, []byte("/Resources"))
	if resIdx < 0 {
		return nil, false
	}
	dictRel := bytes.Index(pageDict[resIdx:], []byte("<<"))
	if dictRel < 0 {
		return nil, false
	}
	resStart := resIdx + dictRel
	resEnd := findMatchingPDFDictEnd(pageDict, resStart)
	if resEnd < 0 {
		return nil, false
	}
	updatedRes, ok := injectFontIntoResourcesDict(pageDict[resStart:resEnd], fontEntry)
	if !ok {
		return nil, false
	}
	out := make([]byte, 0, len(pageDict)+len(fontEntry)+16)
	out = append(out, pageDict[:resStart]...)
	out = append(out, updatedRes...)
	out = append(out, pageDict[resEnd:]...)
	return out, true
}

func findMatchingPDFDictEnd(src []byte, openPos int) int {
	depth := 0
	for i := openPos; i+1 < len(src); i++ {
		if src[i] == '<' && src[i+1] == '<' {
			depth++
			i++
		} else if src[i] == '>' && src[i+1] == '>' {
			depth--
			i++
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

func sanitizePDFVisibleWatermarkASCII(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if r >= 0x20 && r <= 0x7E {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "FDBASE CONFIDENTIAL"
	}
	if len(out) > 80 {
		out = out[:80]
	}
	return out
}

func escapePDFStringLiteral(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		if r < 0x20 || r > 0x7E {
			continue
		}
		switch r {
		case '\\', '(', ')':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func extractPDFDictString(dict []byte, key string) string {
	re := rePDFDictStringVal(key)
	m := re.FindSubmatch(dict)
	if len(m) < 2 {
		return ""
	}
	raw := string(m[1])
	raw = strings.ReplaceAll(raw, `\(`, `(`)
	raw = strings.ReplaceAll(raw, `\)`, `)`)
	raw = strings.ReplaceAll(raw, `\\`, `\`)
	return raw
}

// --- Ed25519 Document Sealing & Verification ---

// SignDocument signs arbitrary document bytes (.pdf/.docx/.xlsx/.pptx) with Ed25519 + SHA-256,
// emitting a standalone .fdbseal.json envelope and optionally embedding a deterministic ISO 32000
// incremental signature metadata object when EmbedInPDF is true.
func SignDocument(docBytes []byte, req SignDocumentRequest) (*SignDocumentResult, error) {
	if len(docBytes) == 0 {
		return nil, errors.New("empty document payload cannot be signed")
	}

	privKey, pubKey, ephemeral, err := resolveEd25519Key(req.PrivateKeyBase64)
	if err != nil {
		return nil, err
	}

	docHash := sha256Hex(docBytes)
	keyID := sha256Hex(pubKey)[:16]
	signedAt := strings.TrimSpace(req.SignedAt)
	if signedAt == "" {
		signedAt = time.Now().UTC().Format(time.RFC3339)
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return nil, fmt.Errorf("generate seal nonce: %w", err)
	}

	// Capture blind watermark fingerprint if already embedded in a PDF.
	var blindFP string
	if bytes.HasPrefix(docBytes, []byte("%PDF-")) {
		if wm, err := ExtractPDFBlindWatermark(docBytes, ""); err == nil && wm != nil {
			blindFP = wm.Fingerprint
		}
	}

	payload := DocumentSealPayload{
		Schema:                    SealSchemaV1,
		Algorithm:                 SealAlgorithmEd25519,
		KeyID:                     keyID,
		Signer:                    strings.TrimSpace(req.Signer),
		Reason:                    strings.TrimSpace(req.Reason),
		Filename:                  strings.TrimSpace(req.Filename),
		MimeType:                  strings.TrimSpace(req.MimeType),
		DocumentSHA256:            docHash,
		DocumentSizeBytes:         int64(len(docBytes)),
		SignedAt:                  signedAt,
		Nonce:                     hex.EncodeToString(nonceBytes),
		BlindWatermarkFingerprint: blindFP,
	}
	if payload.Signer == "" {
		payload.Signer = "FDBase Enterprise Seal"
	}
	if payload.Reason == "" {
		payload.Reason = "Tamper-evident integrity seal"
	}

	canonicalPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal seal payload: %w", err)
	}
	sig := ed25519.Sign(privKey, canonicalPayload)
	pubB64 := base64.StdEncoding.EncodeToString(pubKey)

	env := &DocumentSealEnvelope{
		Schema:          SealSchemaV1,
		Algorithm:       SealAlgorithmEd25519,
		Payload:         payload,
		PayloadSHA256:   sha256Hex(canonicalPayload),
		PublicKeyBase64: pubB64,
		SignatureBase64: base64.StdEncoding.EncodeToString(sig),
	}
	sealJSON, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal seal envelope: %w", err)
	}

	sealFilename := "document.fdbseal.json"
	if fn := strings.TrimSpace(req.Filename); fn != "" {
		sealFilename = fn + ".fdbseal.json"
	}

	res := &SignDocumentResult{
		Envelope:          env,
		SealJSON:          sealJSON,
		SealFilename:      sealFilename,
		KeyID:             keyID,
		PublicKeyBase64:   pubB64,
		EphemeralKey:      ephemeral,
		OriginalSizeBytes: len(docBytes),
		OriginalSHA256:    docHash,
	}

	if req.EmbedInPDF {
		compactSeal, err := json.Marshal(env)
		if err != nil {
			return nil, fmt.Errorf("marshal compact pdf seal: %w", err)
		}
		embeddedPDF, err := buildEmbeddedPDFSeal(docBytes, env, compactSeal)
		if err != nil {
			return nil, err
		}
		res.EmbeddedInPDF = true
		res.EmbeddedPDFBytes = embeddedPDF
		res.EmbeddedPDFSHA256 = sha256Hex(embeddedPDF)
		res.EmbeddedPDFSize = len(embeddedPDF)
		res.OriginalPreserved = bytes.HasPrefix(embeddedPDF, docBytes)
		res.EmbeddedByteRangeTo = len(docBytes)
	}

	return res, nil
}

func buildEmbeddedPDFSeal(origPDF []byte, env *DocumentSealEnvelope, compactSeal []byte) ([]byte, error) {
	info, err := parsePDFTrailerInfo(origPDF)
	if err != nil {
		return nil, fmt.Errorf("embed PDF seal: %w", err)
	}
	sealObjNum := info.nextObjNum
	envB64 := base64.RawURLEncoding.EncodeToString(compactSeal)
	sealBody := fmt.Sprintf(
		"<< /Type /FDBaseSeal /Version (1.0) /Algorithm (%s) /KeyID (%s) /ByteRange [0 %d] /DocumentSHA256 (%s) /Envelope (%s) >>",
		escapePDFStringLiteral(env.Algorithm),
		escapePDFStringLiteral(env.Payload.KeyID),
		len(origPDF),
		escapePDFStringLiteral(env.Payload.DocumentSHA256),
		escapePDFStringLiteral(envB64),
	)
	out := appendPDFIncrementalUpdate(origPDF, info, []pdfObjectDef{
		{num: sealObjNum, body: []byte(sealBody)},
	}, map[string]string{
		"FDBaseSeal": fmt.Sprintf("%d 0 R", sealObjNum),
	})
	return out, nil
}

// VerifyDocument verifies document authenticity and 1-byte tamper-evidence against either a
// detached .fdbseal.json envelope or an embedded ISO 32000 /FDBaseSeal PDF incremental object.
func VerifyDocument(docBytes []byte, req VerifyDocumentRequest) (*VerifyDocumentResult, error) {
	if len(docBytes) == 0 {
		return nil, errors.New("empty document payload")
	}

	res := &VerifyDocumentResult{
		Mode:           "none",
		ActualSHA256:   sha256Hex(docBytes),
		PublicKeyMatch: true,
	}

	// Best-effort blind watermark inspection on PDFs.
	if bytes.HasPrefix(docBytes, []byte("%PDF-")) {
		if wm, err := ExtractPDFBlindWatermark(docBytes, req.WatermarkSecret); err == nil {
			res.BlindWatermark = wm
		}
	}

	var env *DocumentSealEnvelope
	if req.Seal != nil {
		env = req.Seal
		res.Mode = "detached_seal"
	} else if len(bytes.TrimSpace(req.SealJSON)) > 0 {
		var parsed DocumentSealEnvelope
		if err := json.Unmarshal(req.SealJSON, &parsed); err != nil {
			res.Mode = "detached_seal"
			res.Errors = append(res.Errors, fmt.Sprintf("invalid .fdbseal.json: %v", err))
			return res, nil
		}
		env = &parsed
		res.Mode = "detached_seal"
	}

	if env != nil {
		verifyEnvelopeAgainstBytes(res, docBytes, env, req.ExpectedPublicKeyBase64)
		return res, nil
	}

	// No detached seal provided: attempt self-contained embedded /FDBaseSeal PDF verification.
	if !bytes.HasPrefix(docBytes, []byte("%PDF-")) {
		res.Errors = append(res.Errors, "no detached seal provided and document is not a PDF with embedded /FDBaseSeal")
		return res, nil
	}

	res.Mode = "embedded_pdf_seal"
	objs := parseIndirectObjects(docBytes)
	var latestSeal *parsedPDFObj
	for i := range objs {
		if bytes.Contains(objs[i].body, []byte("/Type /FDBaseSeal")) {
			latestSeal = &objs[i]
		}
	}
	if latestSeal == nil {
		res.Errors = append(res.Errors, "no embedded /FDBaseSeal object found in PDF")
		return res, nil
	}

	brMatch := rePDFByteRange.FindSubmatch(latestSeal.body)
	if len(brMatch) < 2 {
		res.Errors = append(res.Errors, "malformed /FDBaseSeal: missing /ByteRange")
		return res, nil
	}
	origLen, err := strconv.Atoi(string(brMatch[1]))
	if err != nil || origLen <= 0 || origLen >= len(docBytes) {
		res.Errors = append(res.Errors, "invalid /FDBaseSeal /ByteRange bounds")
		return res, nil
	}

	envB64 := extractPDFDictString(latestSeal.body, "Envelope")
	if envB64 == "" {
		res.Errors = append(res.Errors, "malformed /FDBaseSeal: missing /Envelope")
		return res, nil
	}
	compactSeal, err := base64.RawURLEncoding.DecodeString(envB64)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("invalid embedded seal base64: %v", err))
		return res, nil
	}
	var parsed DocumentSealEnvelope
	if err := json.Unmarshal(compactSeal, &parsed); err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("invalid embedded seal json: %v", err))
		return res, nil
	}

	// Verify exact byte-for-byte integrity of the appended incremental update so tampering ANY
	// single byte inside the trailer/xref/envelope or appending trailing bytes is immediately caught.
	origSlice := docBytes[:origLen]
	expectedFullPDF, err := buildEmbeddedPDFSeal(origSlice, &parsed, compactSeal)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("reconstruct embedded PDF seal: %v", err))
		return res, nil
	}
	res.IncrementalIntact = bytes.Equal(docBytes, expectedFullPDF)
	if !res.IncrementalIntact {
		res.Errors = append(res.Errors, "embedded PDF incremental seal section was modified or has trailing bytes")
	}

	verifyEnvelopeAgainstBytes(res, origSlice, &parsed, req.ExpectedPublicKeyBase64)
	if !res.IncrementalIntact {
		res.Valid = false
	}
	return res, nil
}

func verifyEnvelopeAgainstBytes(res *VerifyDocumentResult, targetBytes []byte, env *DocumentSealEnvelope, expectedPubB64 string) {
	res.KeyID = env.Payload.KeyID
	res.Signer = env.Payload.Signer
	res.Reason = env.Payload.Reason
	res.SignedAt = env.Payload.SignedAt
	res.PublicKeyBase64 = env.PublicKeyBase64
	res.ExpectedSHA256 = env.Payload.DocumentSHA256
	res.ActualSHA256 = sha256Hex(targetBytes)

	if env.Schema != SealSchemaV1 || env.Payload.Schema != SealSchemaV1 {
		res.Errors = append(res.Errors, fmt.Sprintf("unsupported seal schema %q", env.Schema))
	}
	if env.Algorithm != SealAlgorithmEd25519 || env.Payload.Algorithm != SealAlgorithmEd25519 {
		res.Errors = append(res.Errors, fmt.Sprintf("unsupported seal algorithm %q", env.Algorithm))
	}

	pubKey, err := base64.StdEncoding.DecodeString(strings.TrimSpace(env.PublicKeyBase64))
	if err != nil || len(pubKey) != ed25519.PublicKeySize {
		res.Errors = append(res.Errors, "invalid Ed25519 public_key_base64")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(env.SignatureBase64))
	if err != nil || len(sig) != ed25519.SignatureSize {
		res.Errors = append(res.Errors, "invalid Ed25519 signature_base64")
	}

	if strings.TrimSpace(expectedPubB64) != "" {
		expPub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(expectedPubB64))
		if err != nil || len(expPub) != ed25519.PublicKeySize || subtle.ConstantTimeCompare(pubKey, expPub) != 1 {
			res.PublicKeyMatch = false
			res.Errors = append(res.Errors, "seal public key does not match expected_public_key_base64")
		}
	}

	if len(pubKey) == ed25519.PublicKeySize {
		derivedKeyID := sha256Hex(pubKey)[:16]
		if derivedKeyID != env.Payload.KeyID {
			res.Errors = append(res.Errors, "seal key_id does not match public key fingerprint")
		}
	}

	canonicalPayload, err := json.Marshal(env.Payload)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("marshal seal payload: %v", err))
	} else {
		payloadHash := sha256Hex(canonicalPayload)
		if subtle.ConstantTimeCompare([]byte(payloadHash), []byte(env.PayloadSHA256)) != 1 {
			res.Errors = append(res.Errors, "seal payload_sha256 mismatch (envelope tampered)")
		}
		if len(pubKey) == ed25519.PublicKeySize && len(sig) == ed25519.SignatureSize {
			if ed25519.Verify(ed25519.PublicKey(pubKey), canonicalPayload, sig) {
				res.SignatureValid = true
			} else {
				res.Errors = append(res.Errors, "Ed25519 signature verification failed")
			}
		}
	}

	res.SizeMatch = int64(len(targetBytes)) == env.Payload.DocumentSizeBytes
	if !res.SizeMatch {
		res.Errors = append(res.Errors, fmt.Sprintf("document size mismatch: expected %d bytes, got %d bytes", env.Payload.DocumentSizeBytes, len(targetBytes)))
	}

	res.HashMatch = subtle.ConstantTimeCompare([]byte(res.ActualSHA256), []byte(strings.ToLower(strings.TrimSpace(env.Payload.DocumentSHA256)))) == 1
	if !res.HashMatch {
		res.Errors = append(res.Errors, "document SHA-256 digest mismatch (content modified)")
	}

	res.Valid = len(res.Errors) == 0 && res.SizeMatch && res.HashMatch && res.SignatureValid && res.PublicKeyMatch
}

func resolveEd25519Key(raw string) (ed25519.PrivateKey, ed25519.PublicKey, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, nil, false, fmt.Errorf("generate ephemeral ed25519 key: %w", err)
		}
		return priv, pub, true, nil
	}

	var keyBytes []byte
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil && (len(decoded) == ed25519.SeedSize || len(decoded) == ed25519.PrivateKeySize) {
		keyBytes = decoded
	} else if decoded, err := hex.DecodeString(trimmed); err == nil && (len(decoded) == ed25519.SeedSize || len(decoded) == ed25519.PrivateKeySize) {
		keyBytes = decoded
	} else {
		return nil, nil, false, errors.New("private_key_base64 must be a base64 or hex encoded 32-byte Ed25519 seed or 64-byte private key")
	}

	var priv ed25519.PrivateKey
	if len(keyBytes) == ed25519.SeedSize {
		priv = ed25519.NewKeyFromSeed(keyBytes)
	} else {
		priv = ed25519.PrivateKey(keyBytes)
	}
	pub := priv.Public().(ed25519.PublicKey)
	return priv, pub, false, nil
}

// BuildMinimalValidPDF produces a deterministic, standards-compliant ISO 32000 PDF 1.4 document
// with exact xref byte offsets (useful for self-tests and offline fallback generation).
func BuildMinimalValidPDF(title, bodyText string) []byte {
	if strings.TrimSpace(title) == "" {
		title = "FDBase Document"
	}
	if strings.TrimSpace(bodyText) == "" {
		bodyText = "FDBase Verified PDF"
	}

	stream := fmt.Sprintf("BT\n/F1 14 Tf\n72 720 Td\n(%s) Tj\n0 -24 Td\n/F1 11 Tf\n(%s) Tj\nET\n",
		escapePDFStringLiteral(sanitizePDFVisibleWatermarkASCII(title)),
		escapePDFStringLiteral(sanitizePDFVisibleWatermarkASCII(bodyText)),
	)

	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream),
	}

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objs))
	for i, body := range objs {
		offsets[i] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objs)+1)
	buf.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xrefPos)
	return buf.Bytes()
}
