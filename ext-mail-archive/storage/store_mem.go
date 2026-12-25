package storage

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type dedupRecord struct {
	StableContentFP string
	MessageID       string
	SentAt          time.Time
}

type memPartitionExec struct {
	mu         sync.Mutex
	partitions map[string]PartitionRange
}

func (e *memPartitionExec) CreateMonthlyPartition(_ context.Context, pr PartitionRange) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.partitions == nil {
		e.partitions = make(map[string]PartitionRange)
	}
	e.partitions[pr.Name] = pr
	return nil
}

// MemStore is a thread-safe in-memory implementation of Store mirroring all PG17 invariants
// for deterministic, PostgreSQL-free `-race` testing.
type MemStore struct {
	mu              sync.Mutex
	partExec        *memPartitionExec
	partitions      *PartitionManager
	defaultPartRows int

	accounts        map[string]MailAccount               // id -> account
	folders         map[string]MailFolder                // id -> folder
	threads         map[string]MailThread                // id -> thread
	threadByRoot    map[string]string                    // org|rootHash -> threadID
	dedup           map[string]dedupRecord               // org|canonicalDedupKey -> dedupRecord
	messages        map[string]MailMessage               // id -> message
	msgPartition    map[string]string                    // messageID -> partitionName
	refs            map[string][]MailMessageRef          // messageID -> refs
	refByFolderMsg  map[string]bool                      // folderID|remoteMsgID -> true
	attachments     map[string][]MailAttachment          // messageID -> attachments
	acls            map[string][]MailACLPrincipal        // messageID -> acls
	bccSecrets      map[string]map[string]MailBCCSecret  // messageID -> bccAddr -> secret
	blobs           map[string]MailBlobLedger            // org|sha256 -> ledger
	receipts        map[string]MailEvidenceReceipt       // org|messageID -> receipt
	lastChainHash   map[string]string                    // org -> chainHash
	receiptSeq      int64
	jobs            map[int64]*MailSyncJob
	nextJobID       int64
}

// NewMemStore constructs a ready-to-use in-memory Store.
func NewMemStore() *MemStore {
	pe := &memPartitionExec{partitions: make(map[string]PartitionRange)}
	return &MemStore{
		partExec:       pe,
		partitions:     NewPartitionManager(pe),
		accounts:       make(map[string]MailAccount),
		folders:        make(map[string]MailFolder),
		threads:        make(map[string]MailThread),
		threadByRoot:   make(map[string]string),
		dedup:          make(map[string]dedupRecord),
		messages:       make(map[string]MailMessage),
		msgPartition:   make(map[string]string),
		refs:           make(map[string][]MailMessageRef),
		refByFolderMsg: make(map[string]bool),
		attachments:    make(map[string][]MailAttachment),
		acls:           make(map[string][]MailACLPrincipal),
		bccSecrets:     make(map[string]map[string]MailBCCSecret),
		blobs:          make(map[string]MailBlobLedger),
		receipts:       make(map[string]MailEvidenceReceipt),
		lastChainHash:  make(map[string]string),
		jobs:           make(map[int64]*MailSyncJob),
		nextJobID:      1,
	}
}

func (s *MemStore) UpsertAccount(_ context.Context, acc MailAccount) (*MailAccount, error) {
	if strings.TrimSpace(acc.OrgID) == "" || strings.TrimSpace(acc.EmailAddress) == "" {
		return nil, fmt.Errorf("%w: org_id and email_address are required", ErrInvalidArgument)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	acc.EmailAddress = strings.ToLower(strings.TrimSpace(acc.EmailAddress))
	if acc.AccountKind == "" {
		acc.AccountKind = "user"
	}
	if acc.HotWindowDays <= 0 {
		acc.HotWindowDays = 30
	}
	if acc.Status == "" {
		acc.Status = "pending"
	}
	for id, existing := range s.accounts {
		if existing.OrgID == acc.OrgID && existing.EmailAddress == acc.EmailAddress && existing.DriverType == acc.DriverType {
			acc.ID = id
			acc.CreatedAt = existing.CreatedAt
			acc.UpdatedAt = now
			s.accounts[id] = acc
			cp := acc
			return &cp, nil
		}
	}
	if acc.ID == "" {
		acc.ID = newUUID()
	}
	acc.CreatedAt = now
	acc.UpdatedAt = now
	s.accounts[acc.ID] = acc
	cp := acc
	return &cp, nil
}

func (s *MemStore) GetAccount(_ context.Context, orgID, accountID string) (*MailAccount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	acc, ok := s.accounts[accountID]
	if !ok || acc.OrgID != orgID {
		return nil, ErrNotFound
	}
	cp := acc
	return &cp, nil
}

func (s *MemStore) UpsertFolder(_ context.Context, folder MailFolder) (*MailFolder, error) {
	if strings.TrimSpace(folder.OrgID) == "" || strings.TrimSpace(folder.AccountID) == "" || strings.TrimSpace(folder.RemoteName) == "" {
		return nil, fmt.Errorf("%w: org_id, account_id, remote_name required", ErrInvalidArgument)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if folder.SpecialUse == "" {
		folder.SpecialUse = "custom"
	}
	if folder.SyncPolicy == "" {
		folder.SyncPolicy = "sync"
	}
	for id, existing := range s.folders {
		if existing.AccountID == folder.AccountID && existing.RemoteName == folder.RemoteName {
			folder.ID = id
			folder.UpdatedAt = now
			s.folders[id] = folder
			cp := folder
			return &cp, nil
		}
	}
	if folder.ID == "" {
		folder.ID = newUUID()
	}
	folder.UpdatedAt = now
	s.folders[folder.ID] = folder
	cp := folder
	return &cp, nil
}

func (s *MemStore) ListFolders(_ context.Context, orgID, accountID string) ([]MailFolder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []MailFolder
	for _, f := range s.folders {
		if f.OrgID == orgID && f.AccountID == accountID {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RemoteName < out[j].RemoteName })
	return out, nil
}

func (s *MemStore) UpdateFolderCursor(_ context.Context, folder MailFolder) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.folders[folder.ID]
	if !ok || existing.OrgID != folder.OrgID {
		return ErrNotFound
	}
	folder.UpdatedAt = time.Now().UTC()
	s.folders[folder.ID] = folder
	return nil
}

func (s *MemStore) EnsurePartitionForTime(ctx context.Context, ts time.Time) (PartitionRange, error) {
	return s.partitions.EnsureMonth(ctx, ts)
}

func (s *MemStore) EnsurePartitionWindow(ctx context.Context, now time.Time, futureMonths int) ([]PartitionRange, error) {
	return s.partitions.EnsureWindow(ctx, now, futureMonths)
}

func (s *MemStore) EnsuredPartitions() []string {
	parts := s.partitions.EnsuredPartitions()
	sort.Strings(parts)
	return parts
}

func (s *MemStore) DefaultPartitionRowCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.defaultPartRows
}

func (s *MemStore) IngestMessage(ctx context.Context, in IngestInput) (*IngestResult, error) {
	msg := in.Message
	if strings.TrimSpace(msg.OrgID) == "" || strings.TrimSpace(msg.CanonicalDedupKey) == "" || strings.TrimSpace(msg.StableContentFP) == "" {
		return nil, fmt.Errorf("%w: org_id, canonical_dedup_key, stable_content_fp required", ErrInvalidArgument)
	}
	if msg.SentAt.IsZero() {
		msg.SentAt = time.Now().UTC()
	} else {
		msg.SentAt = msg.SentAt.UTC()
	}

	// Ensure monthly partition exists BEFORE write so normal dates never fall into mail_messages_default.
	pr, pErr := s.partitions.EnsureMonth(ctx, msg.SentAt)

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	dedupLookupKey := msg.OrgID + "|" + msg.CanonicalDedupKey
	res := &IngestResult{}
	if pErr == nil {
		res.PartitionName = pr.Name
	} else {
		res.PartitionName = "mail_messages_default"
	}

	if existingDedup, hit := s.dedup[dedupLookupKey]; hit {
		if existingDedup.StableContentFP == msg.StableContentFP {
			// Legitimate multi-copy dedup hit: NEVER split thread or duplicate message,
			// but MUST run lightweight envelope/BCC enrichment and WORM DKIM evidence upgrade!
			existingMsg := s.messages[existingDedup.MessageID]
			res.MessageID = existingMsg.ID
			res.ThreadID = existingMsg.ThreadID
			res.PartitionName = s.msgPartition[existingMsg.ID]
			res.Deduplicated = true

			// 1. Add folder ref idempotently.
			s.appendRefLocked(in.Ref, existingMsg.ID, existingMsg.SentAt, now)

			// 2. Merge new ACL principals idempotently.
			res.NewACLCount += s.mergeACLsLocked(existingMsg.OrgID, existingMsg.ID, existingMsg.SentAt, existingMsg.ThreadID, in.ACLPrincipals, now)

			// 3. Enrich BCC secrets if new arrival is from Sent or Journal (solves Inbox-then-Sent BCC loss!).
			if len(in.BCCSecrets) > 0 {
				res.BCCEnriched = s.mergeBCCLocked(existingMsg.OrgID, existingMsg.ID, existingMsg.SentAt, existingMsg.ThreadID, existingMsg.SenderUserID, in.BCCSecrets, now)
			}

			// 4. Upgrade WORM evidence if existing is sent_only and new copy carries full DKIM/Received chain!
			newGrade := msg.EvidenceGrade
			if newGrade == "" && in.HasCompleteDKIM {
				newGrade = EvidenceFullDKIM
			}
			if evidenceRank(newGrade) > evidenceRank(existingMsg.EvidenceGrade) && msg.RawEMLSHA256 != "" {
				oldRawSHA := existingMsg.RawEMLSHA256
				existingMsg.EvidenceGrade = newGrade
				existingMsg.RawEMLSHA256 = msg.RawEMLSHA256
				existingMsg.RawEMLBlobKey = msg.RawEMLBlobKey
				existingMsg.RawEMLCompressed = msg.RawEMLCompressed
				existingMsg.RawSizeBytes = msg.RawSizeBytes
				if msg.DKIMSPFStatus != "" && msg.DKIMSPFStatus != "unknown" {
					existingMsg.DKIMSPFStatus = msg.DKIMSPFStatus
				}
				s.messages[existingMsg.ID] = existingMsg
				s.trackBlobsLocked(existingMsg.OrgID, in.BlobsToTrack, now)
				// Release old replaced sent_only WORM blob reference so GC can reclaim it after 24h cooldown (Major-B3).
				if oldRawSHA != "" && oldRawSHA != msg.RawEMLSHA256 {
					s.releaseBlobRefLocked(existingMsg.OrgID, oldRawSHA, now)
				}
				s.recordEvidenceReceiptLocked(existingMsg.OrgID, existingMsg.ID, existingMsg.RawEMLSHA256, existingMsg.RawSizeBytes, existingMsg.DKIMSPFStatus == "pass" || in.HasCompleteDKIM, now)
				res.EvidenceUpgraded = true
			}

			return res, nil
		}

		// Anti-spoof collision: same (org_id, rfc_message_id, from) with DIFFERENT stable_content_fp!
		// NEVER merge ACLs into existing message; isolate as an independent row with auth_warning.
		res.SpoofCollision = true
		msg.CanonicalDedupKey = sha256Hex(msg.CanonicalDedupKey, "collision", msg.StableContentFP)
		msg.SecurityState = SecurityAuthWarning
		in.ThreadRootHash = sha256Hex(in.ThreadRootHash, "collision", msg.StableContentFP)
		dedupLookupKey = msg.OrgID + "|" + msg.CanonicalDedupKey
	}

	// Brand new logical message (or isolated spoof collision).
	if pErr != nil {
		s.defaultPartRows++
	}
	if msg.ID == "" {
		msg.ID = newUUID()
	}
	if msg.ReceivedAt.IsZero() {
		msg.ReceivedAt = now
	}
	if msg.Origin == "" {
		msg.Origin = "external_sync"
	}
	if msg.EvidenceGrade == "" {
		if in.HasCompleteDKIM {
			msg.EvidenceGrade = EvidenceFullDKIM
		} else {
			msg.EvidenceGrade = EvidenceSentOnly
		}
	}
	if msg.DKIMSPFStatus == "" {
		msg.DKIMSPFStatus = "unknown"
	}
	if msg.TriageClass == "" {
		msg.TriageClass = "business_candidate"
	}
	if msg.SecurityState == "" {
		msg.SecurityState = SecurityClean
	}
	if msg.VisibilityScope == "" {
		msg.VisibilityScope = "private_participants"
	}
	if msg.ParseStatus == "" {
		msg.ParseStatus = "ok"
	}
	if msg.SearchTokens == "" {
		// Pre-tokenize subject, public addresses, and clean body ONLY (strictly zero BCC!).
		msg.SearchTokens = BuildSearchTokens(
			msg.Subject,
			msg.FromAddress,
			msg.FromName,
			strings.Join(msg.ToAddresses, " "),
			strings.Join(msg.CcAddresses, " "),
			msg.CleanBodyText,
		)
	}
	msg.CreatedAt = now

	// Upsert org-wide thread on (org_id, root_message_id_hash) — NEVER split by space_id!
	rootHash := in.ThreadRootHash
	if rootHash == "" {
		rootHash = sha256Hex(msg.RFCMessageID, msg.CanonicalDedupKey)
	}
	threadKey := msg.OrgID + "|" + rootHash
	threadID, exists := s.threadByRoot[threadKey]
	if !exists {
		threadID = newUUID()
		subj := in.NormalizedSubject
		if subj == "" {
			subj = msg.Subject
		}
		th := MailThread{
			ID:                 threadID,
			OrgID:              msg.OrgID,
			OriginSpaceID:      msg.OriginSpaceID,
			RootMessageIDHash:  rootHash,
			NormalizedSubject:  subj,
			VisibilityScope:    msg.VisibilityScope,
			SharedSpaceID:      msg.SharedSpaceID,
			FirstSentAt:        msg.SentAt,
			LastSentAt:         msg.SentAt,
			MessageCount:       1,
			HasAttachments:     msg.HasAttachments,
			ParticipantsPublic: collectPublicParticipants(msg),
			ExternalDomains:    dedupeStrings(in.ExternalDomains),
			Intent:             "general",
			Sentiment:          "neutral",
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		s.threads[threadID] = th
		s.threadByRoot[threadKey] = threadID
	} else {
		th := s.threads[threadID]
		th.MessageCount++
		if msg.SentAt.Before(th.FirstSentAt) {
			th.FirstSentAt = msg.SentAt
		}
		if msg.SentAt.After(th.LastSentAt) {
			th.LastSentAt = msg.SentAt
		}
		if msg.HasAttachments {
			th.HasAttachments = true
		}
		th.ParticipantsPublic = dedupeStrings(append(th.ParticipantsPublic, collectPublicParticipants(msg)...))
		th.ExternalDomains = dedupeStrings(append(th.ExternalDomains, in.ExternalDomains...))
		th.UpdatedAt = now
		s.threads[threadID] = th
	}
	msg.ThreadID = threadID

	s.messages[msg.ID] = msg
	s.msgPartition[msg.ID] = res.PartitionName
	s.dedup[dedupLookupKey] = dedupRecord{
		StableContentFP: msg.StableContentFP,
		MessageID:       msg.ID,
		SentAt:          msg.SentAt,
	}

	s.appendRefLocked(in.Ref, msg.ID, msg.SentAt, now)

	if len(in.Attachments) > 0 {
		atts := make([]MailAttachment, len(in.Attachments))
		for i, a := range in.Attachments {
			if a.ID == "" {
				a.ID = newUUID()
			}
			a.OrgID = msg.OrgID
			a.MessageID = msg.ID
			a.SentAt = msg.SentAt
			if a.SecurityFlag == "" {
				a.SecurityFlag = "clean"
			}
			if a.DocRoute == "" {
				a.DocRoute = "archive_only"
			}
			a.CreatedAt = now
			atts[i] = a
		}
		s.attachments[msg.ID] = atts
	}

	res.NewACLCount = s.mergeACLsLocked(msg.OrgID, msg.ID, msg.SentAt, threadID, in.ACLPrincipals, now)
	if len(in.BCCSecrets) > 0 {
		res.BCCEnriched = s.mergeBCCLocked(msg.OrgID, msg.ID, msg.SentAt, threadID, msg.SenderUserID, in.BCCSecrets, now)
	}

	s.trackBlobsLocked(msg.OrgID, in.BlobsToTrack, now)
	if msg.RawEMLSHA256 != "" {
		s.recordEvidenceReceiptLocked(msg.OrgID, msg.ID, msg.RawEMLSHA256, msg.RawSizeBytes, msg.DKIMSPFStatus == "pass" || in.HasCompleteDKIM, now)
	}

	res.MessageID = msg.ID
	res.ThreadID = threadID
	return res, nil
}

func (s *MemStore) appendRefLocked(ref MailMessageRef, msgID string, sentAt, now time.Time) {
	if ref.FolderID == "" && ref.RemoteMsgID == "" {
		return
	}
	fk := ref.FolderID + "|" + ref.RemoteMsgID
	if s.refByFolderMsg[fk] {
		return
	}
	s.refByFolderMsg[fk] = true
	if ref.ID == "" {
		ref.ID = newUUID()
	}
	ref.MessageID = msgID
	ref.SentAt = sentAt
	ref.SyncedAt = now
	s.refs[msgID] = append(s.refs[msgID], ref)
}

func (s *MemStore) mergeACLsLocked(orgID, msgID string, sentAt time.Time, threadID string, incoming []MailACLPrincipal, now time.Time) int {
	added := 0
	existing := s.acls[msgID]
	for _, p := range incoming {
		if p.PrincipalID == "" || p.PrincipalType == "" || p.ParticipantRole == "" {
			continue
		}
		// Enforce DB CHECK constraint: can_view_bcc only for from or compliance_auditor.
		if p.CanViewBCC && p.ParticipantRole != "from" && p.ParticipantRole != "compliance_auditor" {
			p.CanViewBCC = false
		}
		dup := false
		for i := range existing {
			if existing[i].PrincipalType == p.PrincipalType &&
				existing[i].PrincipalID == p.PrincipalID &&
				existing[i].ParticipantRole == p.ParticipantRole {
				if p.CanViewBCC && !existing[i].CanViewBCC {
					existing[i].CanViewBCC = true
				}
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if p.ID == "" {
			p.ID = newUUID()
		}
		p.OrgID = orgID
		p.MessageID = msgID
		p.SentAt = sentAt
		p.ThreadID = threadID
		p.CreatedAt = now
		existing = append(existing, p)
		added++
	}
	s.acls[msgID] = existing
	return added
}

func (s *MemStore) mergeBCCLocked(orgID, msgID string, sentAt time.Time, threadID, senderUserID string, secrets []MailBCCSecret, now time.Time) int {
	m := s.bccSecrets[msgID]
	if m == nil {
		m = make(map[string]MailBCCSecret)
		s.bccSecrets[msgID] = m
	}
	enriched := 0
	var bccACLs []MailACLPrincipal
	for _, sec := range secrets {
		addr := strings.ToLower(strings.TrimSpace(sec.BCCAddress))
		if addr == "" {
			continue
		}
		if _, exists := m[addr]; !exists {
			sec.OrgID = orgID
			sec.MessageID = msgID
			sec.SentAt = sentAt
			sec.BCCAddress = addr
			sec.CreatedAt = now
			m[addr] = sec
			enriched++
		}
		if sec.MatchedUserID != "" {
			bccACLs = append(bccACLs, MailACLPrincipal{
				PrincipalType:   "user",
				PrincipalID:     sec.MatchedUserID,
				ParticipantRole: "bcc",
				CanViewBCC:      false, // BCC recipient sees self_bcc only, NEVER other BCC recipients!
			})
		}
	}
	if senderUserID != "" {
		bccACLs = append(bccACLs, MailACLPrincipal{
			PrincipalType:   "user",
			PrincipalID:     senderUserID,
			ParticipantRole: "from",
			CanViewBCC:      true,
		})
	}
	if len(bccACLs) > 0 {
		s.mergeACLsLocked(orgID, msgID, sentAt, threadID, bccACLs, now)
	}
	return enriched
}

func (s *MemStore) trackBlobsLocked(orgID string, blobs []MailBlobLedger, now time.Time) {
	for _, b := range blobs {
		if b.BlobSHA256 == "" {
			continue
		}
		k := orgID + "|" + b.BlobSHA256
		if cur, ok := s.blobs[k]; ok {
			cur.RefCount++
			cur.GCState = GCStateActive
			cur.ZeroRefSince = nil
			cur.UpdatedAt = now
			s.blobs[k] = cur
		} else {
			b.OrgID = orgID
			if b.RefCount <= 0 {
				b.RefCount = 1
			}
			b.GCState = GCStateActive
			b.CreatedAt = now
			b.UpdatedAt = now
			s.blobs[k] = b
		}
	}
}

func (s *MemStore) recordEvidenceReceiptLocked(orgID, msgID, rawSHA string, rawBytes int64, dkimVerified bool, now time.Time) {
	prev := s.lastChainHash[orgID]
	chain := sha256Hex(prev, rawSHA, now.UTC().Format(time.RFC3339Nano))
	s.receiptSeq++
	s.lastChainHash[orgID] = chain
	s.receipts[orgID+"|"+msgID] = MailEvidenceReceipt{
		Seq:          s.receiptSeq,
		OrgID:        orgID,
		MessageID:    msgID,
		RawEMLSHA256: rawSHA,
		RawEMLBytes:  rawBytes,
		DKIMVerified: dkimVerified,
		ChainHash:    chain,
		IngestedAt:   now,
	}
}

func (s *MemStore) GetMessage(_ context.Context, orgID, messageID string) (*MailMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.messages[messageID]
	if !ok || m.OrgID != orgID {
		return nil, ErrNotFound
	}
	cp := m
	return &cp, nil
}

func (s *MemStore) GetThread(_ context.Context, orgID, threadID string) (*MailThread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	th, ok := s.threads[threadID]
	if !ok || th.OrgID != orgID {
		return nil, ErrNotFound
	}
	cp := th
	return &cp, nil
}

func (s *MemStore) ListMessagesByThread(_ context.Context, orgID, threadID string) ([]MailMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []MailMessage
	for _, m := range s.messages {
		if m.OrgID == orgID && m.ThreadID == threadID {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SentAt.Before(out[j].SentAt) })
	return out, nil
}

func (s *MemStore) ListBCCSecrets(_ context.Context, orgID, messageID string) ([]MailBCCSecret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.bccSecrets[messageID]
	var out []MailBCCSecret
	for _, sec := range m {
		if sec.OrgID == orgID {
			out = append(out, sec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BCCAddress < out[j].BCCAddress })
	return out, nil
}

func (s *MemStore) ListACLPrincipals(_ context.Context, orgID, messageID string) ([]MailACLPrincipal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []MailACLPrincipal
	for _, p := range s.acls[messageID] {
		if p.OrgID == orgID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *MemStore) ListMessageRefs(_ context.Context, orgID, messageID string) ([]MailMessageRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []MailMessageRef
	for _, r := range s.refs[messageID] {
		if r.OrgID == orgID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *MemStore) ListAttachments(_ context.Context, orgID, messageID string) ([]MailAttachment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []MailAttachment
	for _, a := range s.attachments[messageID] {
		if a.OrgID == orgID {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *MemStore) GetEvidenceReceipt(_ context.Context, orgID, messageID string) (*MailEvidenceReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.receipts[orgID+"|"+messageID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := rec
	return &cp, nil
}

func (s *MemStore) SearchMessages(_ context.Context, q SearchQuery) ([]MailMessage, error) {
	if q.OrgID == "" || q.PrincipalType == "" || q.PrincipalID == "" {
		return nil, fmt.Errorf("%w: org_id, principal_type, principal_id required for fail-closed search", ErrInvalidArgument)
	}
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	qTokens := strings.Fields(BuildSearchTokens(q.QueryText))

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	var out []MailMessage
	for _, m := range s.messages {
		if m.OrgID != q.OrgID {
			continue
		}
		if q.FromAddress != "" && !strings.EqualFold(m.FromAddress, q.FromAddress) {
			continue
		}
		if q.After != nil && m.SentAt.Before(*q.After) {
			continue
		}
		if q.Before != nil && m.SentAt.After(*q.Before) {
			continue
		}
		// Fail-closed ACL check.
		allowed := false
		for _, p := range s.acls[m.ID] {
			if p.PrincipalType == q.PrincipalType && p.PrincipalID == q.PrincipalID {
				if p.ExpiresAt == nil || p.ExpiresAt.After(now) {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			continue
		}
		if len(qTokens) > 0 {
			tokSet := make(map[string]struct{})
			for _, t := range strings.Fields(m.SearchTokens) {
				tokSet[t] = struct{}{}
			}
			matched := true
			for _, qt := range qTokens {
				if _, ok := tokSet[qt]; !ok {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SentAt.After(out[j].SentAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// --- 24h CAS GC Cooldown State Machine ---

func (s *MemStore) AcquireBlobRef(_ context.Context, orgID, sha256Hex, blobKey, blobKind string, sizeBytes int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	k := orgID + "|" + sha256Hex
	if cur, ok := s.blobs[k]; ok {
		needForcePut := cur.GCState == GCStateDeleting
		cur.RefCount++
		cur.GCState = GCStateActive
		cur.ZeroRefSince = nil
		cur.UpdatedAt = now
		s.blobs[k] = cur
		return needForcePut, nil
	}
	s.blobs[k] = MailBlobLedger{
		OrgID:      orgID,
		BlobSHA256: sha256Hex,
		BlobKey:    blobKey,
		BlobKind:   blobKind,
		SizeBytes:  sizeBytes,
		RefCount:   1,
		GCState:    GCStateActive,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	return false, nil
}

func (s *MemStore) ReleaseBlobRef(_ context.Context, orgID, sha256Hex string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.releaseBlobRefLocked(orgID, sha256Hex, now) {
		return ErrNotFound
	}
	return nil
}

func (s *MemStore) releaseBlobRefLocked(orgID, sha256Hex string, now time.Time) bool {
	k := orgID + "|" + sha256Hex
	cur, ok := s.blobs[k]
	if !ok {
		return false
	}
	if cur.RefCount > 0 {
		cur.RefCount--
	}
	if cur.RefCount == 0 && cur.ZeroRefSince == nil {
		ts := now.UTC()
		cur.ZeroRefSince = &ts
	}
	cur.UpdatedAt = now.UTC()
	s.blobs[k] = cur
	return true
}

func (s *MemStore) SetBlobLegalHold(_ context.Context, orgID, sha256Hex string, delta int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := orgID + "|" + sha256Hex
	cur, ok := s.blobs[k]
	if !ok {
		return ErrNotFound
	}
	cur.LegalHoldCount = max(0, cur.LegalHoldCount+delta)
	cur.UpdatedAt = time.Now().UTC()
	s.blobs[k] = cur
	return nil
}

func (s *MemStore) ClaimExpiredBlobsForGC(_ context.Context, orgID string, now time.Time, cooldown time.Duration, limit int) ([]MailBlobLedger, error) {
	if cooldown <= 0 {
		cooldown = DefaultGCCooldown
	}
	if limit <= 0 {
		limit = 100
	}
	cutoff := now.UTC().Add(-cooldown)

	s.mu.Lock()
	defer s.mu.Unlock()
	var claimed []MailBlobLedger
	for k, cur := range s.blobs {
		if orgID != "" && cur.OrgID != orgID {
			continue
		}
		if cur.RefCount != 0 || cur.LegalHoldCount != 0 || cur.GCState != GCStateActive || cur.ZeroRefSince == nil {
			continue
		}
		if cur.ZeroRefSince.After(cutoff) {
			continue
		}
		if cur.RetainUntil != nil && cur.RetainUntil.After(now.UTC()) {
			continue
		}
		cur.GCState = GCStateDeleting
		cur.UpdatedAt = now.UTC()
		s.blobs[k] = cur
		claimed = append(claimed, cur)
		if len(claimed) >= limit {
			break
		}
	}
	return claimed, nil
}

func (s *MemStore) FinalizeGCBlob(_ context.Context, orgID, sha256Hex string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := orgID + "|" + sha256Hex
	cur, ok := s.blobs[k]
	if !ok {
		return false, nil
	}
	// If concurrent ingest revived the blob (gc_state='active' or ref_count>0), NEVER delete!
	if cur.GCState != GCStateDeleting || cur.RefCount > 0 || cur.LegalHoldCount > 0 {
		return false, nil
	}
	delete(s.blobs, k)
	return true, nil
}

func (s *MemStore) GetBlobLedger(_ context.Context, orgID, sha256Hex string) (*MailBlobLedger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.blobs[orgID+"|"+sha256Hex]
	if !ok {
		return nil, ErrNotFound
	}
	cp := cur
	return &cp, nil
}

// --- Chained Single-Slice Sync Job Queue ---

func (s *MemStore) EnqueueJob(_ context.Context, job MailSyncJob) (*MailSyncJob, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enqueueJobLocked(job)
}

func (s *MemStore) enqueueJobLocked(job MailSyncJob) (*MailSyncJob, bool, error) {
	now := time.Now().UTC()
	if job.MaxAttempts <= 0 {
		job.MaxAttempts = 8
	}
	if job.RunAfter.IsZero() {
		job.RunAfter = now
	}
	if job.ProviderBucket == "" {
		job.ProviderBucket = "default"
	}
	// Enforce chained single-slice invariant: at most 1 active cold_backfill per folder_id.
	if job.JobType == "cold_backfill" && job.FolderID != "" {
		for _, existing := range s.jobs {
			if existing.FolderID == job.FolderID &&
				existing.JobType == "cold_backfill" &&
				(existing.Status == "queued" || existing.Status == "running") {
				cp := *existing
				return &cp, false, nil
			}
		}
	}
	if job.DedupeKey != "" {
		for _, existing := range s.jobs {
			if existing.OrgID == job.OrgID &&
				existing.DedupeKey == job.DedupeKey &&
				(existing.Status == "queued" || existing.Status == "running") {
				cp := *existing
				return &cp, false, nil
			}
		}
	}
	job.ID = s.nextJobID
	s.nextJobID++
	job.Status = "queued"
	job.CreatedAt = now
	job.UpdatedAt = now
	cp := job
	s.jobs[job.ID] = &cp
	out := cp
	return &out, true, nil
}

func (s *MemStore) DequeueJob(_ context.Context, minPriority int16, workerID string, lease time.Duration, now time.Time) (*MailSyncJob, error) {
	if lease <= 0 {
		lease = 120 * time.Second
	}
	now = now.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()

	// Collect folders currently held by a live running job (per-folder single-flight lock).
	busyFolders := make(map[string]bool)
	for _, j := range s.jobs {
		if j.Status == "running" && j.FolderID != "" && j.LockedUntil != nil && j.LockedUntil.After(now) {
			busyFolders[j.FolderID] = true
		}
	}

	var candidates []*MailSyncJob
	for _, j := range s.jobs {
		if j.Status != "queued" || j.RunAfter.After(now) || j.Priority < minPriority {
			continue
		}
		if j.FolderID != "" && busyFolders[j.FolderID] {
			continue
		}
		candidates = append(candidates, j)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Priority != candidates[j].Priority {
			return candidates[i].Priority > candidates[j].Priority
		}
		if !candidates[i].RunAfter.Equal(candidates[j].RunAfter) {
			return candidates[i].RunAfter.Before(candidates[j].RunAfter)
		}
		return candidates[i].ID < candidates[j].ID
	})

	chosen := candidates[0]
	until := now.Add(lease)
	chosen.Status = "running"
	chosen.LockedBy = workerID
	chosen.LockedUntil = &until
	chosen.Attempt++
	chosen.UpdatedAt = now
	out := *chosen
	return &out, nil
}

func (s *MemStore) CompleteJobAndChainNext(_ context.Context, jobID int64, nextSlice *MailSyncJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[jobID]
	if !ok {
		return ErrNotFound
	}
	j.Status = "completed"
	j.LockedUntil = nil
	j.UpdatedAt = time.Now().UTC()
	if nextSlice != nil {
		if _, _, err := s.enqueueJobLocked(*nextSlice); err != nil {
			return err
		}
	}
	return nil
}

func (s *MemStore) FailJob(_ context.Context, jobID int64, errMsg string, retryAfter time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[jobID]
	if !ok {
		return ErrNotFound
	}
	j.LastError = errMsg
	j.LockedUntil = nil
	j.UpdatedAt = time.Now().UTC()
	if j.Attempt >= j.MaxAttempts {
		j.Status = "dead_letter"
	} else {
		j.Status = "queued"
		j.RunAfter = retryAfter.UTC()
	}
	return nil
}

func (s *MemStore) ReclaimExpiredLeases(_ context.Context, now time.Time) (int, error) {
	now = now.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	reclaimed := 0
	for _, j := range s.jobs {
		if j.Status == "running" && j.LockedUntil != nil && !j.LockedUntil.After(now) {
			if j.Attempt >= j.MaxAttempts {
				j.Status = "dead_letter"
			} else {
				j.Status = "queued"
				j.RunAfter = now
			}
			j.LockedUntil = nil
			j.UpdatedAt = now
			reclaimed++
		}
	}
	return reclaimed, nil
}

func collectPublicParticipants(msg MailMessage) []string {
	all := make([]string, 0, 1+len(msg.ToAddresses)+len(msg.CcAddresses))
	if msg.FromAddress != "" {
		all = append(all, strings.ToLower(strings.TrimSpace(msg.FromAddress)))
	}
	for _, a := range msg.ToAddresses {
		if s := strings.ToLower(strings.TrimSpace(a)); s != "" {
			all = append(all, s)
		}
	}
	for _, a := range msg.CcAddresses {
		if s := strings.ToLower(strings.TrimSpace(a)); s != "" {
			all = append(all, s)
		}
	}
	return dedupeStrings(all)
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || slices.Contains(out, s) {
			continue
		}
		out = append(out, s)
	}
	return out
}
