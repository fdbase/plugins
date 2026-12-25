package mime

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/cas"
	"github.com/fdbase/plugins/ext-mail-archive/storage"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

func TestCJKCharsetsAndBrokenFoxmailSplitRFC2047(t *testing.T) {
	// 1. Standard GBK Base64 encoded-word.
	gbkBytes, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte("外贸询盘报价单_2026"))
	if err != nil {
		t.Fatalf("encode GB18030: %v", err)
	}
	// Simulate Foxmail splitting a 2-byte GBK character right across two adjacent encoded-words!
	mid := 3 // Odd index splits the second Chinese character in half!
	splitHeader := fmt.Sprintf("=?gbk?B?%s?= =?GBK?B?%s?=",
		base64.StdEncoding.EncodeToString(gbkBytes[:mid]),
		base64.StdEncoding.EncodeToString(gbkBytes[mid:]),
	)
	if got := DecodeHeader(splitHeader); got != "外贸询盘报价单_2026" {
		t.Fatalf("broken split GBK header decoded as %q, want %q", got, "外贸询盘报价单_2026")
	}

	// 2. Undeclared raw 8-bit GBK header.
	if got := DecodeHeader(string(gbkBytes)); got != "外贸询盘报价单_2026" {
		t.Fatalf("raw 8-bit GBK decoded as %q", got)
	}

	// 3. Big5 and Shift-JIS.
	big5Bytes, _ := traditionalchinese.Big5.NewEncoder().Bytes([]byte("出貨通知單"))
	big5Hdr := "=?Big5?B?" + base64.StdEncoding.EncodeToString(big5Bytes) + "?="
	if got := DecodeHeader(big5Hdr); got != "出貨通知單" {
		t.Fatalf("Big5 decoded as %q", got)
	}
	sjisBytes, _ := japanese.ShiftJIS.NewEncoder().Bytes([]byte("見積書送付"))
	sjisHdr := "=?Shift_JIS?B?" + base64.StdEncoding.EncodeToString(sjisBytes) + "?="
	if got := DecodeHeader(sjisHdr); got != "見積書送付" {
		t.Fatalf("Shift_JIS decoded as %q", got)
	}

	// 4. RFC 2231 continuation + path traversal sanitization.
	disp := `attachment; filename*0*=utf-8''../../%E6%8A%A5%E4%BB%B7; filename*1*=%E5%8D%95.pdf`
	fn := ExtractFilename(disp, "")
	if fn != "报价单.pdf" {
		t.Fatalf("RFC 2231 sanitized filename = %q, want 报价单.pdf", fn)
	}
}

func TestStreamingParseCASDedupInlineCIDAndExchangeJournal(t *testing.T) {
	ctx := context.Background()
	casStore, err := cas.NewLocalCASStore(t.TempDir(), 64<<20)
	if err != nil {
		t.Fatalf("NewLocalCASStore: %v", err)
	}
	defer casStore.Close()

	parser := NewStreamingParser(casStore, ParserConfig{
		SpillThreshold: 1024, // Force spill to TMPDIR even on small test messages to exercise spill cleanup!
		TempDir:        t.TempDir(),
		WORMPolicy:     "adaptive_dkim",
	})

	orgID := "11111111-1111-1111-1111-111111111111"
	pdfBytes := bytes.Repeat([]byte("%PDF-1.7-QUOTE-CONTENT-"), 120)
	logoBytes := []byte("\x89PNG\r\n\x1a\nsmall-logo")

	innerEML := strings.Join([]string{
		"From: Alice <alice@corp.com>",
		"To: buyer@bosch.com",
		"Cc: ops@corp.com",
		"Subject: =?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte("Re: 报价确认 PO-2026-88")) + "?=",
		"Date: Fri, 25 Dec 2026 08:30:00 +0000",
		"Message-ID: <quote-88@corp.com>",
		"DKIM-Signature: v=1; a=rsa-sha256; d=corp.com; s=s1; bh=abc; b=xyz",
		"Received: from mail.corp.com by mx.bosch.com; Fri, 25 Dec 2026 08:30:01 +0000",
		"Authentication-Results: mx.bosch.com; dkim=pass header.d=corp.com",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="b1"`,
		"",
		"--b1",
		"Content-Type: text/plain; charset=utf-8",
		"Content-Transfer-Encoding: quoted-printable",
		"",
		"Hello Buyer,=0D=0APlease find attached PO-2026-88 quotation.",
		"--b1",
		`Content-Type: image/png; name="logo.png"`,
		"Content-Transfer-Encoding: base64",
		"Content-Disposition: inline; filename=\"logo.png\"",
		"Content-ID: <logo-cid-1@corp.com>",
		"",
		base64.StdEncoding.EncodeToString(logoBytes),
		"--b1",
		`Content-Type: application/pdf; name="PO-2026-88.pdf"`,
		"Content-Transfer-Encoding: base64",
		`Content-Disposition: attachment; filename="PO-2026-88.pdf"`,
		"",
		base64.StdEncoding.EncodeToString(pdfBytes),
		"--b1--",
	}, "\r\n")

	// Wrap inside an Exchange Envelope Journaling wrapper carrying a hidden BCC recipient!
	journalEML := strings.Join([]string{
		"From: journal@corp.com",
		"To: archive@corp.com",
		"Subject: Journal Report",
		"X-MS-Journal-Report:",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="j1"`,
		"",
		"--j1",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Sender: alice@corp.com",
		"Recipient: buyer@bosch.com",
		"Recipient: ops@corp.com",
		"Recipient: secret-boss@corp.com",
		"--j1",
		"Content-Type: message/rfc822",
		"",
		innerEML,
		"--j1--",
	}, "\r\n")

	parsed, err := parser.ParseStream(ctx, strings.NewReader(journalEML), ParseOptions{
		OrgID:            orgID,
		SourceFolderRole: "journal",
		InternalDate:     time.Date(2026, 12, 25, 8, 30, 5, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("ParseStream failed: %v", err)
	}
	if parsed.Message.RFCMessageID != "quote-88@corp.com" {
		t.Fatalf("unwrapped Message-ID = %q", parsed.Message.RFCMessageID)
	}
	if parsed.NormalizedSubject != "报价确认 PO-2026-88" {
		t.Fatalf("NormalizedSubject = %q", parsed.NormalizedSubject)
	}
	if !parsed.HasCompleteDKIM || parsed.Message.EvidenceGrade != storage.EvidenceFullDKIM {
		t.Fatalf("expected full_dkim evidence, got grade=%s dkim=%v", parsed.Message.EvidenceGrade, parsed.HasCompleteDKIM)
	}
	if parsed.Message.RawEMLSHA256 == "" {
		t.Fatalf("expected compressed WORM .eml archived in CAS")
	}
	// CRITICAL (Blocker-B1): verify archived raw_eml in CAS is strictly the pure inner message/rfc822,
	// containing ZERO outer X-MS-Journal-Report text and ZERO plaintext BCC addresses!
	rc, _, err := casStore.Get(ctx, orgID, parsed.Message.RawEMLSHA256, "")
	if err != nil {
		t.Fatalf("read archived raw_eml from CAS: %v", err)
	}
	gzr, err := gzip.NewReader(rc)
	if err != nil {
		_ = rc.Close()
		t.Fatalf("gunzip raw_eml: %v", err)
	}
	rawArchivedBytes, _ := io.ReadAll(gzr)
	_ = gzr.Close()
	_ = rc.Close()
	rawArchivedStr := string(rawArchivedBytes)
	if strings.Contains(rawArchivedStr, "X-MS-Journal-Report") || strings.Contains(rawArchivedStr, "secret-boss@corp.com") {
		t.Fatalf("CRITICAL: outer Journal report or plaintext BCC leaked into archived raw_eml!")
	}
	if !strings.Contains(rawArchivedStr, "Message-ID: <quote-88@corp.com>") {
		t.Fatalf("archived raw_eml missing inner RFC 5322 message")
	}
	// Verify BCC secret was extracted from journal envelope and NOT leaked into HeadersSafe!
	if len(parsed.ExtractedBCC) != 1 || parsed.ExtractedBCC[0].BCCAddress != "secret-boss@corp.com" {
		t.Fatalf("expected 1 extracted BCC secret-boss@corp.com, got %+v", parsed.ExtractedBCC)
	}
	for k := range parsed.Message.HeadersSafe {
		if strings.Contains(strings.ToLower(k), "bcc") {
			t.Fatalf("BCC header leaked into HeadersSafe: %q", k)
		}
	}
	// Verify inline CID logo (<15 KiB) marked inline_ignored and real PDF attachment counted as 1.
	if parsed.Message.AttachmentCount != 1 || len(parsed.Attachments) != 2 {
		t.Fatalf("expected 1 business attachment + 1 inline logo, got count=%d total=%d", parsed.Message.AttachmentCount, len(parsed.Attachments))
	}
	if !parsed.Attachments[0].IsInline || parsed.Attachments[0].DocRoute != "inline_ignored" || parsed.Attachments[0].ContentID != "logo-cid-1@corp.com" {
		t.Fatalf("inline CID mismatch: %+v", parsed.Attachments[0])
	}
	if parsed.Attachments[1].IsInline || parsed.Attachments[1].Filename != "PO-2026-88.pdf" {
		t.Fatalf("business attachment mismatch: %+v", parsed.Attachments[1])
	}
}

func TestSentVsInboxStableContentFPWithExternalDisclaimer(t *testing.T) {
	ctx := context.Background()
	casStore, _ := cas.NewLocalCASStore(t.TempDir(), 64<<20)
	defer casStore.Close()
	parser := NewStreamingParser(casStore, ParserConfig{})
	orgID := "11111111-1111-1111-1111-111111111111"

	sentEML := "From: alice@corp.com\r\nTo: bob@corp.com\r\nBcc: boss@corp.com\r\nSubject: Price Update\r\nDate: Fri, 25 Dec 2026 09:00:00 +0000\r\nMessage-ID: <p1@corp.com>\r\n\r\nUnit price is USD 12.50."
	inboxEML := "Received: from mx1 by mx2\r\nDKIM-Signature: v=1; d=corp.com\r\nFrom: alice@corp.com\r\nTo: bob@corp.com\r\nSubject: Price Update\r\nDate: Fri, 25 Dec 2026 09:00:00 +0000\r\nMessage-ID: <p1@corp.com>\r\n\r\nUnit price is USD 12.50.\r\n\r\nCAUTION: This email originated from outside the organization."

	pSent, err := parser.ParseStream(ctx, strings.NewReader(sentEML), ParseOptions{OrgID: orgID, SourceFolderRole: "sent"})
	if err != nil {
		t.Fatalf("parse sent: %v", err)
	}
	pInbox, err := parser.ParseStream(ctx, strings.NewReader(inboxEML), ParseOptions{OrgID: orgID, SourceFolderRole: "inbox"})
	if err != nil {
		t.Fatalf("parse inbox: %v", err)
	}
	if pSent.Message.StableContentFP != pInbox.Message.StableContentFP {
		t.Fatalf("Sent and Inbox StableContentFP diverged: sent=%s inbox=%s", pSent.Message.StableContentFP, pInbox.Message.StableContentFP)
	}
	if pSent.Message.CanonicalDedupKey != pInbox.Message.CanonicalDedupKey {
		t.Fatalf("Sent and Inbox CanonicalDedupKey diverged")
	}
}

func TestMultiLineBCCHeadersExtractAllRecipients(t *testing.T) {
	ctx := context.Background()
	parser := NewStreamingParser(nil, ParserConfig{WORMPolicy: "cas_stripped"})
	raw := strings.Join([]string{
		"From: alice@corp.com",
		"To: bob@corp.com",
		"Bcc: secret1@corp.com",
		"Bcc: secret2@corp.com, secret3@corp.com",
		"Subject: Multi BCC",
		"Date: Fri, 25 Dec 2026 09:00:00 +0000",
		"Message-ID: <multi-bcc@corp.com>",
		"",
		"Hello",
	}, "\r\n")
	parsed, err := parser.ParseStream(ctx, strings.NewReader(raw), ParseOptions{
		OrgID:            "11111111-1111-1111-1111-111111111111",
		SourceFolderRole: "sent",
	})
	if err != nil {
		t.Fatalf("ParseStream: %v", err)
	}
	if len(parsed.ExtractedBCC) != 3 {
		t.Fatalf("expected all 3 BCC recipients across multiple Bcc headers, got %+v", parsed.ExtractedBCC)
	}
}
