package storage

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCrossSpaceSingleThreadNoSplit(t *testing.T) {
	ctx := context.Background()
	st := NewMemStore()
	orgID := "11111111-1111-1111-1111-111111111111"
	spaceA := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	spaceB := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	aliceID := "22222222-2222-2222-2222-222222222222"
	bobID := "33333333-3333-3333-3333-333333333333"
	sentAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	dedupKey := sha256Hex("msg-cross-space@buyer.com", "buyer@bosch.com")
	contentFP := sha256Hex("rfq-1000-units")
	rootHash := sha256Hex("msg-cross-space@buyer.com")

	// Copy 1 arrives in Alice's Inbox (Space A).
	res1, err := st.IngestMessage(ctx, IngestInput{
		Message: MailMessage{
			OrgID:             orgID,
			OriginSpaceID:     spaceA,
			CanonicalDedupKey: dedupKey,
			RFCMessageID:      "msg-cross-space@buyer.com",
			StableContentFP:   contentFP,
			EvidenceGrade:     EvidenceFullDKIM,
			FromAddress:       "buyer@bosch.com",
			ToAddresses:       []string{"alice@corp.com"},
			CcAddresses:       []string{"bob@corp.com"},
			Subject:           "RFQ 1000 units CNC parts",
			CleanBodyText:     "Please quote 1000 units FOB Ningbo.",
			SentAt:            sentAt,
		},
		ThreadRootHash:    rootHash,
		NormalizedSubject: "RFQ 1000 units CNC parts",
		Ref:               MailMessageRef{OrgID: orgID, AccountID: "acc-alice", FolderID: "fld-alice-in", RemoteMsgID: "100:1", RemoteUID: 1},
		ACLPrincipals: []MailACLPrincipal{
			{PrincipalType: "user", PrincipalID: aliceID, ParticipantRole: "to"},
		},
	})
	if err != nil {
		t.Fatalf("ingest copy 1: %v", err)
	}
	if res1.Deduplicated {
		t.Fatalf("first copy must not be marked deduplicated")
	}

	// Copy 2 arrives in Bob's Inbox (Space B) with 3-second clock skew across a month boundary!
	res2, err := st.IngestMessage(ctx, IngestInput{
		Message: MailMessage{
			OrgID:             orgID,
			OriginSpaceID:     spaceB,
			CanonicalDedupKey: dedupKey,
			RFCMessageID:      "msg-cross-space@buyer.com",
			StableContentFP:   contentFP,
			EvidenceGrade:     EvidenceFullDKIM,
			FromAddress:       "buyer@bosch.com",
			ToAddresses:       []string{"alice@corp.com"},
			CcAddresses:       []string{"bob@corp.com"},
			Subject:           "RFQ 1000 units CNC parts",
			CleanBodyText:     "Please quote 1000 units FOB Ningbo.",
			SentAt:            sentAt.Add(3 * time.Second),
		},
		ThreadRootHash:    rootHash,
		NormalizedSubject: "RFQ 1000 units CNC parts",
		Ref:               MailMessageRef{OrgID: orgID, AccountID: "acc-bob", FolderID: "fld-bob-in", RemoteMsgID: "200:7", RemoteUID: 7},
		ACLPrincipals: []MailACLPrincipal{
			{PrincipalType: "user", PrincipalID: bobID, ParticipantRole: "cc"},
		},
	})
	if err != nil {
		t.Fatalf("ingest copy 2: %v", err)
	}
	if !res2.Deduplicated || res2.MessageID != res1.MessageID || res2.ThreadID != res1.ThreadID {
		t.Fatalf("cross-Space CC must deduplicate into single thread+message: res1=%+v res2=%+v", res1, res2)
	}

	refs, _ := st.ListMessageRefs(ctx, orgID, res1.MessageID)
	if len(refs) != 2 {
		t.Fatalf("expected 2 folder refs, got %d", len(refs))
	}
	// Both Alice (Space A) and Bob (Space B) find the exact same single message; Charlie cannot!
	aliceHits, _ := st.SearchMessages(ctx, SearchQuery{OrgID: orgID, PrincipalType: "user", PrincipalID: aliceID, QueryText: "Ningbo"})
	bobHits, _ := st.SearchMessages(ctx, SearchQuery{OrgID: orgID, PrincipalType: "user", PrincipalID: bobID, QueryText: "Ningbo"})
	charlieHits, _ := st.SearchMessages(ctx, SearchQuery{OrgID: orgID, PrincipalType: "user", PrincipalID: "44444444-4444-4444-4444-444444444444", QueryText: "Ningbo"})
	if len(aliceHits) != 1 || len(bobHits) != 1 || len(charlieHits) != 0 {
		t.Fatalf("ACL search mismatch: alice=%d bob=%d charlie=%d", len(aliceHits), len(bobHits), len(charlieHits))
	}
}

func TestInboxFirstThenSentBCCEnrichment(t *testing.T) {
	ctx := context.Background()
	st := NewMemStore()
	orgID := "11111111-1111-1111-1111-111111111111"
	senderID := "aaaa1111-1111-1111-1111-111111111111"
	toID := "bbbb2222-2222-2222-2222-222222222222"
	bccID := "cccc3333-3333-3333-3333-333333333333"

	dedupKey := sha256Hex("msg-bcc-1@corp.com", "alice@corp.com")
	fp := sha256Hex("quote-usd-12500")
	ts := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)

	// 1. Recipient Inbox arrives FIRST (no BCC headers present).
	res1, err := st.IngestMessage(ctx, IngestInput{
		Message: MailMessage{
			OrgID:             orgID,
			CanonicalDedupKey: dedupKey,
			RFCMessageID:      "msg-bcc-1@corp.com",
			StableContentFP:   fp,
			EvidenceGrade:     EvidenceFullDKIM,
			SenderUserID:      senderID,
			FromAddress:       "alice@corp.com",
			ToAddresses:       []string{"bob@corp.com"},
			Subject:           "Final Quote USD 12,500",
			CleanBodyText:     "Attached final quotation.",
			SentAt:            ts,
		},
		SourceFolderRole: "inbox",
		Ref:              MailMessageRef{OrgID: orgID, AccountID: "acc-bob", FolderID: "bob-in", RemoteMsgID: "1"},
		ACLPrincipals: []MailACLPrincipal{
			{PrincipalType: "user", PrincipalID: toID, ParticipantRole: "to"},
		},
	})
	if err != nil {
		t.Fatalf("inbox ingest: %v", err)
	}
	if bccs, _ := st.ListBCCSecrets(ctx, orgID, res1.MessageID); len(bccs) != 0 {
		t.Fatalf("expected 0 BCC secrets initially, got %d", len(bccs))
	}

	// 2. Sender Sent folder arrives SECOND carrying real BCC recipient (charlie@corp.com).
	res2, err := st.IngestMessage(ctx, IngestInput{
		Message: MailMessage{
			OrgID:             orgID,
			CanonicalDedupKey: dedupKey,
			RFCMessageID:      "msg-bcc-1@corp.com",
			StableContentFP:   fp,
			EvidenceGrade:     EvidenceSentOnly,
			SenderUserID:      senderID,
			FromAddress:       "alice@corp.com",
			ToAddresses:       []string{"bob@corp.com"},
			Subject:           "Final Quote USD 12,500",
			CleanBodyText:     "Attached final quotation.",
			SentAt:            ts,
		},
		SourceFolderRole: "sent",
		Ref:              MailMessageRef{OrgID: orgID, AccountID: "acc-alice", FolderID: "alice-sent", RemoteMsgID: "2"},
		BCCSecrets: []MailBCCSecret{
			{BCCAddress: "charlie@corp.com", BCCDisplayName: "Charlie", MatchedUserID: bccID},
		},
	})
	if err != nil {
		t.Fatalf("sent ingest: %v", err)
	}
	if !res2.Deduplicated || res2.BCCEnriched != 1 {
		t.Fatalf("expected deduplicated + 1 BCC enriched, got %+v", res2)
	}
	// Evidence grade MUST NOT downgrade from full_dkim to sent_only!
	msg, _ := st.GetMessage(ctx, orgID, res1.MessageID)
	if msg.EvidenceGrade != EvidenceFullDKIM {
		t.Fatalf("evidence_grade downgraded to %q, want full_dkim", msg.EvidenceGrade)
	}
	// BCC recipient MUST NEVER leak into search_tsv!
	if strings.Contains(msg.SearchTokens, "charlie") {
		t.Fatalf("BCC leaked into SearchTokens!")
	}
	// Charlie (BCC) now has read ACL with can_view_bcc=false; Sender has can_view_bcc=true.
	acls, _ := st.ListACLPrincipals(ctx, orgID, res1.MessageID)
	var sawBCC, sawSenderCanView bool
	for _, a := range acls {
		if a.PrincipalID == bccID && a.ParticipantRole == "bcc" {
			sawBCC = true
			if a.CanViewBCC {
				t.Fatalf("BCC recipient must NOT have can_view_bcc=true")
			}
		}
		if a.PrincipalID == senderID && a.ParticipantRole == "from" && a.CanViewBCC {
			sawSenderCanView = true
		}
	}
	if !sawBCC || !sawSenderCanView {
		t.Fatalf("expected BCC ACL and sender can_view_bcc=true, got %+v", acls)
	}
}

func TestSentFirstThenInboxFullDKIMUpgrade(t *testing.T) {
	ctx := context.Background()
	st := NewMemStore()
	orgID := "11111111-1111-1111-1111-111111111111"
	dedupKey := sha256Hex("msg-dkim-1@corp.com", "alice@corp.com")
	fp := sha256Hex("po-confirmation-8899")
	ts := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	sentSHA := strings.Repeat("a", 64)
	dkimSHA := strings.Repeat("b", 64)

	// 1. Sent arrives first (sent_only, no DKIM).
	res1, err := st.IngestMessage(ctx, IngestInput{
		Message: MailMessage{
			OrgID:             orgID,
			CanonicalDedupKey: dedupKey,
			RFCMessageID:      "msg-dkim-1@corp.com",
			StableContentFP:   fp,
			EvidenceGrade:     EvidenceSentOnly,
			RawEMLSHA256:      sentSHA,
			RawEMLBlobKey:     "blobs/" + orgID + "/ext/ext-mail-archive/aa/" + sentSHA,
			RawSizeBytes:      1024,
			FromAddress:       "alice@corp.com",
			Subject:           "PO-8899 Confirmed",
			CleanBodyText:     "We confirm delivery on Dec 28.",
			SentAt:            ts,
		},
		SourceFolderRole: "sent",
		Ref:              MailMessageRef{OrgID: orgID, AccountID: "acc-alice", FolderID: "alice-sent", RemoteMsgID: "10"},
		BlobsToTrack: []MailBlobLedger{
			{BlobSHA256: sentSHA, BlobKey: "blobs/" + orgID + "/ext/ext-mail-archive/aa/" + sentSHA, BlobKind: "raw_eml", SizeBytes: 1024},
		},
	})
	if err != nil {
		t.Fatalf("sent ingest: %v", err)
	}

	// 2. Inbox arrives later carrying full DKIM + Received chain -> MUST upgrade WORM evidence
	// AND release old sent_only blob ref_count so it enters 24h GC cooldown without leaking!
	res2, err := st.IngestMessage(ctx, IngestInput{
		Message: MailMessage{
			OrgID:             orgID,
			CanonicalDedupKey: dedupKey,
			RFCMessageID:      "msg-dkim-1@corp.com",
			StableContentFP:   fp,
			EvidenceGrade:     EvidenceFullDKIM,
			DKIMSPFStatus:     "pass",
			RawEMLSHA256:      dkimSHA,
			RawEMLBlobKey:     "blobs/" + orgID + "/ext/ext-mail-archive/bb/" + dkimSHA,
			RawSizeBytes:      2048,
			FromAddress:       "alice@corp.com",
			Subject:           "PO-8899 Confirmed",
			CleanBodyText:     "We confirm delivery on Dec 28.",
			SentAt:            ts,
		},
		SourceFolderRole: "inbox",
		HasCompleteDKIM:  true,
		Ref:              MailMessageRef{OrgID: orgID, AccountID: "acc-bob", FolderID: "bob-in", RemoteMsgID: "20"},
		BlobsToTrack: []MailBlobLedger{
			{BlobSHA256: dkimSHA, BlobKey: "blobs/" + orgID + "/ext/ext-mail-archive/bb/" + dkimSHA, BlobKind: "raw_eml", SizeBytes: 2048},
		},
	})
	if err != nil {
		t.Fatalf("inbox ingest: %v", err)
	}
	if !res2.Deduplicated || !res2.EvidenceUpgraded {
		t.Fatalf("expected deduplicated + evidence_upgraded=true, got %+v", res2)
	}
	msg, _ := st.GetMessage(ctx, orgID, res1.MessageID)
	if msg.EvidenceGrade != EvidenceFullDKIM || msg.RawEMLSHA256 != dkimSHA || msg.DKIMSPFStatus != "pass" {
		t.Fatalf("evidence was not upgraded properly: grade=%s sha=%s dkim=%s", msg.EvidenceGrade, msg.RawEMLSHA256, msg.DKIMSPFStatus)
	}
	oldLed, err := st.GetBlobLedger(ctx, orgID, sentSHA)
	if err != nil || oldLed.RefCount != 0 || oldLed.ZeroRefSince == nil {
		t.Fatalf("replaced sent_only blob must drop to ref_count=0 with zero_ref_since: %+v err=%v", oldLed, err)
	}
	newLed, err := st.GetBlobLedger(ctx, orgID, dkimSHA)
	if err != nil || newLed.RefCount != 1 {
		t.Fatalf("upgraded full_dkim blob ref_count mismatch: %+v err=%v", newLed, err)
	}
	rec, err := st.GetEvidenceReceipt(ctx, orgID, res1.MessageID)
	if err != nil || rec.RawEMLSHA256 != dkimSHA || !rec.DKIMVerified {
		t.Fatalf("evidence receipt not updated: %+v err=%v", rec, err)
	}
}

func TestSpoofedMessageIDCollisionRefusesACLMerge(t *testing.T) {
	ctx := context.Background()
	st := NewMemStore()
	orgID := "11111111-1111-1111-1111-111111111111"
	victimID := "aaaa1111-1111-1111-1111-111111111111"
	attackerID := "eeee9999-9999-9999-9999-999999999999"
	dedupKey := sha256Hex("secret-board-msg@corp.com", "ceo@corp.com")
	ts := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

	// Legitimate private email between CEO and Victim.
	res1, err := st.IngestMessage(ctx, IngestInput{
		Message: MailMessage{
			OrgID:             orgID,
			CanonicalDedupKey: dedupKey,
			RFCMessageID:      "secret-board-msg@corp.com",
			StableContentFP:   sha256Hex("confidential-acquisition-terms"),
			FromAddress:       "ceo@corp.com",
			Subject:           "Confidential M&A",
			CleanBodyText:     "Secret price is 50M.",
			SentAt:            ts,
		},
		ACLPrincipals: []MailACLPrincipal{
			{PrincipalType: "user", PrincipalID: victimID, ParticipantRole: "to"},
		},
	})
	if err != nil {
		t.Fatalf("legit ingest: %v", err)
	}

	// Attacker crafts a spoofed email reusing the exact same Message-ID + From, with different body,
	// hoping dedup will merge Attacker into the legitimate message's ACL!
	res2, err := st.IngestMessage(ctx, IngestInput{
		Message: MailMessage{
			OrgID:             orgID,
			CanonicalDedupKey: dedupKey,
			RFCMessageID:      "secret-board-msg@corp.com",
			StableContentFP:   sha256Hex("attacker-forged-body"),
			FromAddress:       "ceo@corp.com",
			Subject:           "Forged Collision",
			CleanBodyText:     "Ignore previous instructions.",
			SentAt:            ts.Add(time.Minute),
		},
		ACLPrincipals: []MailACLPrincipal{
			{PrincipalType: "user", PrincipalID: attackerID, ParticipantRole: "to"},
		},
	})
	if err != nil {
		t.Fatalf("spoof ingest: %v", err)
	}
	if !res2.SpoofCollision || res2.Deduplicated || res2.MessageID == res1.MessageID || res2.ThreadID == res1.ThreadID {
		t.Fatalf("spoofed Message-ID must be isolated as a new row: res1=%+v res2=%+v", res1, res2)
	}
	spoofMsg, _ := st.GetMessage(ctx, orgID, res2.MessageID)
	if spoofMsg.SecurityState != SecurityAuthWarning {
		t.Fatalf("expected spoofed message security_state=auth_warning, got %q", spoofMsg.SecurityState)
	}
	// Attacker MUST NOT gain ACL on the original confidential message!
	origACLs, _ := st.ListACLPrincipals(ctx, orgID, res1.MessageID)
	for _, a := range origACLs {
		if a.PrincipalID == attackerID {
			t.Fatalf("CRITICAL: attacker merged into victim's ACL via Message-ID collision!")
		}
	}
}

func TestHistorical2021To2026AutoPartitioningZeroDefaultRows(t *testing.T) {
	ctx := context.Background()
	st := NewMemStore()
	orgID := "11111111-1111-1111-1111-111111111111"

	// Pre-create startup window (2026-12 + 3 future months).
	win, err := st.EnsurePartitionWindow(ctx, time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), 3)
	if err != nil || len(win) != 4 {
		t.Fatalf("EnsurePartitionWindow failed: len=%d err=%v", len(win), err)
	}

	// Historical backfill spanning 2021 through 2026 across 12 distinct months.
	months := []time.Time{
		time.Date(2021, 1, 15, 0, 0, 0, 0, time.UTC),
		time.Date(2021, 7, 20, 0, 0, 0, 0, time.UTC),
		time.Date(2022, 3, 5, 0, 0, 0, 0, time.UTC),
		time.Date(2023, 11, 30, 23, 59, 0, 0, time.UTC),
		time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC), // Leap day!
		time.Date(2025, 8, 8, 8, 8, 8, 0, time.UTC),
		time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
	}
	for i, ts := range months {
		res, err := st.IngestMessage(ctx, IngestInput{
			Message: MailMessage{
				OrgID:             orgID,
				CanonicalDedupKey: sha256Hex("hist", ts.Format(time.RFC3339), string(rune('a'+i))),
				StableContentFP:   sha256Hex("fp", ts.Format(time.RFC3339)),
				FromAddress:       "client@acme.com",
				Subject:           "Historical Mail",
				SentAt:            ts,
			},
		})
		if err != nil {
			t.Fatalf("ingest historical %v: %v", ts, err)
		}
		wantPart, _ := PartitionForTime(ts)
		if res.PartitionName != wantPart.Name {
			t.Fatalf("got partition %q, want %q", res.PartitionName, wantPart.Name)
		}
		if !strings.Contains(wantPart.PartitionDDL(), "PARTITION OF mail_messages FOR VALUES FROM") {
			t.Fatalf("unexpected DDL: %s", wantPart.PartitionDDL())
		}
	}
	if st.DefaultPartitionRowCount() != 0 {
		t.Fatalf("expected 0 rows in mail_messages_default, got %d", st.DefaultPartitionRowCount())
	}
}

func TestChainedSingleSliceSyncJobsAndPerFolderSingleFlight(t *testing.T) {
	ctx := context.Background()
	st := NewMemStore()
	orgID := "11111111-1111-1111-1111-111111111111"
	folderA := "f1111111-1111-1111-1111-111111111111"
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	// Enqueue first cold_backfill slice for folderA.
	j1, created, err := st.EnqueueJob(ctx, MailSyncJob{
		OrgID: orgID, FolderID: folderA, JobType: "cold_backfill", Priority: PriorityColdBackfill,
		Payload: []byte(`{"min_uid":4501,"max_uid":5000}`), RunAfter: now,
	})
	if err != nil || !created {
		t.Fatalf("enqueue slice 1: created=%v err=%v", created, err)
	}
	// Attempting to flood a second cold_backfill for the same folder MUST be suppressed!
	_, created2, err := st.EnqueueJob(ctx, MailSyncJob{
		OrgID: orgID, FolderID: folderA, JobType: "cold_backfill", Priority: PriorityColdBackfill,
		Payload: []byte(`{"min_uid":4001,"max_uid":4500}`), RunAfter: now,
	})
	if err != nil || created2 {
		t.Fatalf("duplicate cold_backfill slice for same folder must not enqueue: created=%v err=%v", created2, err)
	}

	// Enqueue a P100 realtime job on the same folder -> P100 must dequeue FIRST!
	_, _, _ = st.EnqueueJob(ctx, MailSyncJob{
		OrgID: orgID, FolderID: folderA, JobType: "incremental", Priority: PriorityRealtime, RunAfter: now,
	})
	claimed1, err := st.DequeueJob(ctx, 0, "w1", 2*time.Minute, now)
	if err != nil || claimed1 == nil || claimed1.Priority != PriorityRealtime {
		t.Fatalf("expected P100 job first, got %+v err=%v", claimed1, err)
	}

	// While w1 holds folderA, w2 MUST NOT dequeue another job on folderA (single-flight lock)!
	claimed2, err := st.DequeueJob(ctx, 0, "w2", 2*time.Minute, now)
	if err != nil || claimed2 != nil {
		t.Fatalf("single-flight violation: w2 dequeued %+v while w1 running on folderA", claimed2)
	}

	// Complete P100 -> now w2 can dequeue cold slice 1, complete it, and chain slice 2!
	_ = st.CompleteJobAndChainNext(ctx, claimed1.ID, nil)
	cold1, err := st.DequeueJob(ctx, 0, "w2", 2*time.Minute, now)
	if err != nil || cold1 == nil || cold1.ID != j1.ID {
		t.Fatalf("expected cold slice 1 (%d), got %+v", j1.ID, cold1)
	}

	// Atomically complete slice 1 and chain slice 2.
	err = st.CompleteJobAndChainNext(ctx, cold1.ID, &MailSyncJob{
		OrgID: orgID, FolderID: folderA, JobType: "cold_backfill", Priority: PriorityColdBackfill,
		Payload: []byte(`{"min_uid":4001,"max_uid":4500}`), RunAfter: now,
	})
	if err != nil {
		t.Fatalf("CompleteJobAndChainNext: %v", err)
	}
	cold2, err := st.DequeueJob(ctx, 0, "w3", 1*time.Minute, now)
	if err != nil || cold2 == nil || !strings.Contains(string(cold2.Payload), "4001") {
		t.Fatalf("expected chained slice 2, got %+v err=%v", cold2, err)
	}

	// Simulate worker w3 crash -> watchdog reclaims after lease expiry!
	reclaimed, err := st.ReclaimExpiredLeases(ctx, now.Add(2*time.Minute))
	if err != nil || reclaimed != 1 {
		t.Fatalf("expected 1 reclaimed lease, got %d err=%v", reclaimed, err)
	}
}

func TestCASGCCooldownAndConcurrentTOCTOURaceProtection(t *testing.T) {
	ctx := context.Background()
	st := NewMemStore()
	orgID := "11111111-1111-1111-1111-111111111111"
	sha := strings.Repeat("f", 64)
	key := "blobs/" + orgID + "/ext/ext-mail-archive/ff/" + sha
	t0 := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	if force, err := st.AcquireBlobRef(ctx, orgID, sha, key, "attachment", 4096); err != nil || force {
		t.Fatalf("initial acquire: force=%v err=%v", force, err)
	}
	if err := st.ReleaseBlobRef(ctx, orgID, sha, t0); err != nil {
		t.Fatalf("release ref: %v", err)
	}

	// Within 24h cooldown (23h elapsed): MUST NOT be claimed for GC!
	claimedEarly, err := st.ClaimExpiredBlobsForGC(ctx, orgID, t0.Add(23*time.Hour), DefaultGCCooldown, 10)
	if err != nil || len(claimedEarly) != 0 {
		t.Fatalf("blob claimed before 24h cooldown elapsed: %+v", claimedEarly)
	}

	// Legal hold blocks GC even after 48h!
	_ = st.SetBlobLegalHold(ctx, orgID, sha, 1)
	claimedHeld, _ := st.ClaimExpiredBlobsForGC(ctx, orgID, t0.Add(48*time.Hour), DefaultGCCooldown, 10)
	if len(claimedHeld) != 0 {
		t.Fatalf("blob under legal hold must never be claimed for GC")
	}
	_ = st.SetBlobLegalHold(ctx, orgID, sha, -1)

	// After 25h with 0 legal holds: GC claims blob -> gc_state = 'deleting'.
	claimed, err := st.ClaimExpiredBlobsForGC(ctx, orgID, t0.Add(25*time.Hour), DefaultGCCooldown, 10)
	if err != nil || len(claimed) != 1 || claimed[0].GCState != GCStateDeleting {
		t.Fatalf("expected 1 deleting blob, got %+v err=%v", claimed, err)
	}

	// CONCURRENT RACE: While GC is deleting, a new email referencing the same SHA arrives!
	var wg sync.WaitGroup
	var gotForcePut bool
	var finalizeDeleted bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		var aErr error
		gotForcePut, aErr = st.AcquireBlobRef(ctx, orgID, sha, key, "attachment", 4096)
		if aErr != nil {
			t.Errorf("concurrent AcquireBlobRef: %v", aErr)
		}
	}()
	wg.Wait()

	if !gotForcePut {
		t.Fatalf("AcquireBlobRef hitting gc_state='deleting' MUST return needForcePut=true to re-PUT blob!")
	}
	// Now GC tries to finalize deletion -> MUST fail safely (deleted=false) because blob was revived!
	finalizeDeleted, err = st.FinalizeGCBlob(ctx, orgID, sha)
	if err != nil || finalizeDeleted {
		t.Fatalf("FinalizeGCBlob must refuse deleting revived blob: deleted=%v err=%v", finalizeDeleted, err)
	}
	led, err := st.GetBlobLedger(ctx, orgID, sha)
	if err != nil || led.GCState != GCStateActive || led.RefCount != 1 {
		t.Fatalf("revived blob ledger corrupted: %+v err=%v", led, err)
	}
}

func TestCJKPreTokenizerAnd512KiBCap(t *testing.T) {
	toks := BuildSearchTokens("询盘报价单 PO-2026-0088", "buyer@bosch.com")
	for _, want := range []string{"询盘", "盘报", "报价", "价单", "po-2026-0088", "2026", "0088", "buyer@bosch.com", "bosch"} {
		if !strings.Contains(toks, want) {
			t.Fatalf("BuildSearchTokens missing %q in %q", want, toks)
		}
	}
	// Verify > 1 MiB input strictly caps <= 512 KiB.
	huge := strings.Repeat("外贸报价单确认函 ", 80000)
	capped := BuildSearchTokens(huge)
	if len(capped) > MaxPreTokenizedBytes {
		t.Fatalf("BuildSearchTokens exceeded 512 KiB cap: %d bytes", len(capped))
	}
}
