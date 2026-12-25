package driver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

func TestModifiedUTF7AndMultilingualFolderClassification(t *testing.T) {
	// Standard IMAP Modified UTF-7 for "已发送" is "&XfJT0ZAB-".
	if got := DecodeModifiedUTF7("&XfJT0ZAB-"); got != "已发送" {
		t.Fatalf("DecodeModifiedUTF7(&XfJT0ZAB-) = %q, want 已发送", got)
	}
	if got := DecodeModifiedUTF7("A&-B"); got != "A&B" {
		t.Fatalf("DecodeModifiedUTF7(A&-B) = %q, want A&B", got)
	}

	role, policy := ClassifyFolder([]string{`\HasNoChildren`}, "已发送", "&XfJT0ZAB-")
	if role != "sent" || policy != "sync" {
		t.Fatalf("已发送 classified as role=%q policy=%q, want sent/sync", role, policy)
	}
	role2, policy2 := ClassifyFolder([]string{`\Trash`}, "Deleted Items", "Deleted Items")
	if role2 != "trash" || policy2 != "skip" {
		t.Fatalf("Trash classified as role=%q policy=%q, want trash/skip", role2, policy2)
	}
}

func TestProviderProfilesAndDomainLimiter(t *testing.T) {
	netease := LookupProviderProfile("netease")
	if !netease.SendIDBeforeSelect || netease.MaxConnPerAccount != 2 {
		t.Fatalf("netease profile unexpected: %+v", netease)
	}
	tencent := LookupProviderProfile("tencent_exmail")
	if tencent.MaxConnPerAccount != 2 || tencent.MaxFetchBatch != 20 {
		t.Fatalf("tencent profile unexpected: %+v", tencent)
	}

	lim := NewDomainLimiter()
	rel1, err := lim.Acquire(context.Background(), "dom:tencent", 1)
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	ctxShort, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := lim.Acquire(ctxShort, "dom:tencent", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected limiter saturation timeout, got %v", err)
	}
	rel1()
}

func TestIMAPDriverStreamingPeekNetEaseIDAndUIDValidityReconcile(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var (
		mu              sync.Mutex
		sawIDCommand    bool
		sawUnseenSearch bool
		sawBodyNoPeek   bool
		currentValidity = int64(1001)
		bodyFetchCount  int
	)

	eml1 := "From: buyer@bosch.com\r\nTo: sales@corp.com\r\nMessage-ID: <m1@bosch.com>\r\nSubject: Inquiry 1\r\n\r\nHello 1"
	eml2 := "From: buyer@bosch.com\r\nTo: sales@corp.com\r\nMessage-ID: <m2@bosch.com>\r\nSubject: Inquiry 2\r\n\r\nHello 2"

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				bw := bufio.NewWriter(conn)
				writeLine := func(s string) {
					_, _ = bw.WriteString(s + "\r\n")
					_ = bw.Flush()
				}
				writeLine("* OK [CAPABILITY IMAP4rev1 CONDSTORE ID SPECIAL-USE] Mock IMAP Ready")
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					tag, rest, ok := strings.Cut(line, " ")
					if !ok {
						continue
					}
					upper := strings.ToUpper(rest)
					switch {
					case strings.HasPrefix(upper, "CAPABILITY"):
						writeLine("* CAPABILITY IMAP4rev1 CONDSTORE ID SPECIAL-USE")
						writeLine(tag + " OK CAPABILITY completed")
					case strings.HasPrefix(upper, "LOGIN"):
						writeLine(tag + " OK LOGIN completed")
					case strings.HasPrefix(upper, "ID "):
						mu.Lock()
						sawIDCommand = true
						mu.Unlock()
						writeLine(`* ID ("name" "MockNetEase")`)
						writeLine(tag + " OK ID completed")
					case strings.HasPrefix(upper, "LIST "):
						writeLine(`* LIST (\HasNoChildren) "/" "INBOX"`)
						writeLine(`* LIST (\Sent \HasNoChildren) "/" "&XfJT0ZAB-"`)
						writeLine(`* LIST (\Trash \HasNoChildren) "/" "Deleted"`)
						writeLine(tag + " OK LIST completed")
					case strings.HasPrefix(upper, "EXAMINE "):
						mu.Lock()
						val := currentValidity
						mu.Unlock()
						writeLine(fmt.Sprintf("* OK [UIDVALIDITY %d] UIDs valid", val))
						writeLine("* OK [HIGHESTMODSEQ 42] modseq")
						writeLine(tag + " OK [READ-ONLY] EXAMINE completed")
					case strings.HasPrefix(upper, "UID SEARCH"):
						if strings.Contains(upper, "UNSEEN") {
							mu.Lock()
							sawUnseenSearch = true
							mu.Unlock()
						}
						writeLine("* SEARCH 10 11")
						writeLine(tag + " OK SEARCH completed")
					case strings.HasPrefix(upper, "UID FETCH") && strings.Contains(upper, "HEADER.FIELDS (MESSAGE-ID)"):
						// Reconciliation response: UID 10 -> m1 (already known), UID 11 -> m2 (missing).
						h1 := "Message-ID: <m1@bosch.com>\r\n\r\n"
						h2 := "Message-ID: <m2@bosch.com>\r\n\r\n"
						_, _ = fmt.Fprintf(bw, "* 1 FETCH (UID 10 RFC822.SIZE %d BODY[HEADER.FIELDS (MESSAGE-ID)] {%d}\r\n%s)\r\n", len(eml1), len(h1), h1)
						_, _ = fmt.Fprintf(bw, "* 2 FETCH (UID 11 RFC822.SIZE %d BODY[HEADER.FIELDS (MESSAGE-ID)] {%d}\r\n%s)\r\n", len(eml2), len(h2), h2)
						_ = bw.Flush()
						writeLine(tag + " OK FETCH completed")
					case strings.HasPrefix(upper, "UID FETCH"):
						if !strings.Contains(upper, "BODY.PEEK[]") {
							mu.Lock()
							sawBodyNoPeek = true
							mu.Unlock()
						}
						if strings.Contains(rest, "10") {
							mu.Lock()
							bodyFetchCount++
							mu.Unlock()
							_, _ = fmt.Fprintf(bw, "* 1 FETCH (UID 10 INTERNALDATE \"25-Dec-2026 08:00:00 +0000\" RFC822.SIZE %d BODY[] {%d}\r\n%s)\r\n", len(eml1), len(eml1), eml1)
						}
						if strings.Contains(rest, "11") {
							mu.Lock()
							bodyFetchCount++
							mu.Unlock()
							_, _ = fmt.Fprintf(bw, "* 2 FETCH (UID 11 INTERNALDATE \"25-Dec-2026 08:05:00 +0000\" RFC822.SIZE %d BODY[] {%d}\r\n%s)\r\n", len(eml2), len(eml2), eml2)
						}
						_ = bw.Flush()
						writeLine(tag + " OK FETCH completed")
					case strings.HasPrefix(upper, "LOGOUT"):
						writeLine("* BYE logging out")
						writeLine(tag + " OK LOGOUT completed")
						return
					default:
						writeLine(tag + " OK")
					}
				}
			}(c)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	drv := NewIMAPDriver(DialerOptions{UsePlainTCP: true}, nil)
	acc := storage.MailAccount{
		ID:             "acc-1",
		OrgID:          "org-1",
		EmailAddress:   "sales@corp.com",
		ProviderPreset: "netease",
		Config:         map[string]any{"imap_host": host, "imap_port": port},
	}
	creds := &TransientCreds{Username: "sales@corp.com", Password: "app-password", AuthMode: "password"}

	// 1. DiscoverFolders verifies NetEase ID command + Modified UTF-7 decoding ("已发送").
	folders, err := drv.DiscoverFolders(context.Background(), acc, creds)
	if err != nil {
		t.Fatalf("DiscoverFolders: %v", err)
	}
	if len(folders) != 3 || folders[1].DisplayName != "已发送" || folders[1].SpecialUse != "sent" {
		t.Fatalf("unexpected folders: %+v", folders)
	}
	mu.Lock()
	if !sawIDCommand {
		t.Fatalf("NetEase driver failed to send RFC 2971 ID command")
	}
	mu.Unlock()

	// 2. Incremental SyncWindow streams via BODY.PEEK[] without UID SEARCH UNSEEN.
	var received []string
	res, err := drv.SyncWindow(context.Background(), SyncWindowRequest{
		Account: acc,
		Folder:  storage.MailFolder{RemoteName: "INBOX", UIDValidity: 1001, LastUID: 0},
		Mode:    "incremental",
	}, creds, func(_ context.Context, env RawMessageEnvelope, r io.Reader) error {
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		received = append(received, fmt.Sprintf("%d:%s", env.RemoteUID, string(b)))
		return nil
	})
	if err != nil {
		t.Fatalf("SyncWindow incremental: %v", err)
	}
	if res.FetchedCount != 2 || res.LastUID != 11 || res.HighestModSeq != 42 || len(received) != 2 {
		t.Fatalf("unexpected sync result: %+v received=%d", res, len(received))
	}
	mu.Lock()
	if sawUnseenSearch || sawBodyNoPeek {
		t.Fatalf("forbidden IMAP behavior: unseen=%v bodyNoPeek=%v", sawUnseenSearch, sawBodyNoPeek)
	}
	// 3. Simulate UIDVALIDITY reset (1001 -> 2002): m1 is already known so ONLY m2 body should be downloaded!
	currentValidity = 2002
	bodyFetchCount = 0
	mu.Unlock()

	reconcileRes, err := drv.SyncWindow(context.Background(), SyncWindowRequest{
		Account: acc,
		Folder:  storage.MailFolder{RemoteName: "INBOX", UIDValidity: 1001, LastUID: 11},
		Mode:    "incremental",
		KnownMessageIDLookup: func(_ context.Context, rfcMsgID string) (string, bool) {
			if rfcMsgID == "m1@bosch.com" {
				return "existing-uuid-m1", true
			}
			return "", false
		},
	}, creds, func(_ context.Context, _ RawMessageEnvelope, r io.Reader) error {
		_, _ = io.Copy(io.Discard, r)
		return nil
	})
	if err != nil {
		t.Fatalf("UIDVALIDITY reconcile: %v", err)
	}
	if reconcileRes.UIDValidity != 2002 || len(reconcileRes.ReconciledUIDs) != 1 || reconcileRes.ReconciledUIDs[0].MessageID != "existing-uuid-m1" {
		t.Fatalf("UIDVALIDITY reconciliation mismatch: %+v", reconcileRes)
	}
	mu.Lock()
	fetches := bodyFetchCount
	mu.Unlock()
	if fetches != 1 {
		t.Fatalf("expected zero-body reconcile for m1 and only 1 body fetch for m2, got %d body fetches", fetches)
	}
}

func TestOfflineImportMBOXRDConsecutiveCRLFAndSandboxAndZeroGPLPSTGuard(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()
	secretFile := filepath.Join(outsideDir, "secret.eml")
	_ = os.WriteFile(secretFile, []byte("From: ceo@corp.com\r\nSubject: Secret\r\n\r\nTop secret"), 0o600)

	mboxPath := filepath.Join(dir, "legacy.mbox")
	// Include CRLF endings AND consecutive blank lines to prove DKIM body bytes are never mutated!
	mboxContent := strings.Join([]string{
		"From alice@corp.com Fri Dec 25 08:00:00 2026",
		"From: alice@corp.com",
		"Subject: First MBOX mail",
		"",
		"Line 1",
		"",
		"",
		">From escaped line in MBOXRD",
		"",
		"From bob@corp.com Fri Dec 25 09:00:00 2026",
		"From: bob@corp.com",
		"Subject: Second MBOX mail",
		"",
		"Body 2",
	}, "\r\n")
	if err := os.WriteFile(mboxPath, []byte(mboxContent), 0o600); err != nil {
		t.Fatalf("write mbox: %v", err)
	}

	drv := NewOfflineImportDriver(OfflineOptions{
		AllowedImportRoot:    dir,
		MaxMessageBytes:      1 << 20,
		MaxTotalArchiveBytes: 2 << 20,
	})
	var bodies []string
	res, err := drv.SyncWindow(context.Background(), SyncWindowRequest{
		Account: storage.MailAccount{Config: map[string]any{"import_path": mboxPath}},
	}, nil, func(_ context.Context, _ RawMessageEnvelope, r io.Reader) error {
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		bodies = append(bodies, string(b))
		return nil
	})
	if err != nil || res.FetchedCount != 2 || len(bodies) != 2 {
		t.Fatalf("MBOX import failed: res=%+v bodies=%d err=%v", res, len(bodies), err)
	}
	// Verify CRLF + consecutive blank lines + MBOXRD unescaping preserved identically!
	if !strings.Contains(bodies[0], "Line 1\r\n\r\n\r\nFrom escaped line in MBOXRD") {
		t.Fatalf("MBOXRD CRLF / consecutive blank lines corrupted: %q", bodies[0])
	}

	// Verify path escape outside AllowedImportRoot is rejected (Blocker-B3).
	if _, err := drv.Probe(context.Background(), storage.MailAccount{Config: map[string]any{"import_path": secretFile}}, nil); !errors.Is(err, ErrUnsafeImportPath) {
		t.Fatalf("expected ErrUnsafeImportPath for outside file, got %v", err)
	}
	// Verify symlink pointing outside AllowedImportRoot is rejected (Blocker-B3).
	symPath := filepath.Join(dir, "evil.eml")
	if err := os.Symlink(secretFile, symPath); err == nil {
		if _, err := drv.Probe(context.Background(), storage.MailAccount{Config: map[string]any{"import_path": symPath}}, nil); !errors.Is(err, ErrUnsafeImportPath) {
			t.Fatalf("expected ErrUnsafeImportPath for symlink escape, got %v", err)
		}
	}

	// Verify .pst files hit zero-GPL out-of-process guard (Decision 4A).
	pstPath := filepath.Join(dir, "outlook.pst")
	_ = os.WriteFile(pstPath, []byte("mock-pst"), 0o600)
	if _, err := drv.Probe(context.Background(), storage.MailAccount{Config: map[string]any{"import_path": pstPath}}, nil); !errors.Is(err, ErrPSTOutOfProcessRequired) {
		t.Fatalf("expected ErrPSTOutOfProcessRequired for .pst, got %v", err)
	}
}

func TestIMAPDefaultSSRFBlocksMetadataAndPrivateIPs(t *testing.T) {
	drv := NewIMAPDriver(DialerOptions{}, nil)
	creds := &TransientCreds{Username: "u@corp.com", Password: "pw", AuthMode: "password"}
	for _, badHost := range []string{"169.254.169.254", "127.0.0.1", "fd00:ec2::254", "localhost", "10.0.0.5"} {
		_, err := drv.Probe(context.Background(), storage.MailAccount{
			EmailAddress: "u@corp.com",
			Config:       map[string]any{"imap_host": badHost, "imap_port": 993},
		}, creds)
		if err == nil || (!strings.Contains(err.Error(), "blocked") && !strings.Contains(err.Error(), "forbidden")) {
			t.Fatalf("expected SSRF block for %q, got %v", badHost, err)
		}
	}
}
