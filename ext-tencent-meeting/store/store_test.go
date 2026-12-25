package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
)

func TestMemoryStoreCRUDAndPersistence(t *testing.T) {
	ctx := context.Background()
	jsonFile := filepath.Join(t.TempDir(), "state.json")

	st, err := Open(ctx, "", jsonFile)
	if err != nil {
		t.Fatalf("Open fallback failed: %v", err)
	}
	if st.Mode() != StorageModeJSON {
		t.Fatalf("expected json mode, got %s", st.Mode())
	}

	// 1. SyncBinding strips secrets from ConfigMeta
	b, err := st.UpsertSyncBinding(ctx, SyncBinding{
		SpaceSlug: "eng",
		AuthMode:  "enterprise_aksk",
		ConfigMeta: map[string]any{
			"app_id":     "app_123",
			"secret_key": "SHOULD_BE_DROPPED",
			"fdbase_pat": "SHOULD_BE_DROPPED",
		},
	})
	if err != nil {
		t.Fatalf("UpsertSyncBinding failed: %v", err)
	}
	if _, hasSecret := b.ConfigMeta["secret_key"]; hasSecret {
		t.Fatalf("secret_key must not persist in ConfigMeta")
	}
	if _, hasPAT := b.ConfigMeta["fdbase_pat"]; hasPAT {
		t.Fatalf("fdbase_pat must not persist in ConfigMeta")
	}

	// 2. Quota circuit breaker
	until := time.Now().UTC().Add(24 * time.Hour)
	if err := st.SetQuotaBlockedUntil(ctx, "eng", until); err != nil {
		t.Fatalf("SetQuotaBlockedUntil failed: %v", err)
	}
	gotB, err := st.GetSyncBinding(ctx, "eng")
	if err != nil || gotB.Status != "quota_blocked" || gotB.QuotaBlockedUntil == nil {
		t.Fatalf("unexpected quota binding state: %+v, err=%v", gotB, err)
	}

	// 3. Meeting import alias lookup + monotonic upgrade + external_rev bump
	t0 := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	res1, err := st.UpsertMeetingImport(ctx, "eng", normalizer.CanonicalMeetingPayload{
		SourceChannel: normalizer.ChannelBrowserCompanion,
		QualityRank:   normalizer.QualityBrowserCapture,
		ExternalIDs:   normalizer.ExternalIDSet{SharingID: "cw_100"},
		Title:         "周例会",
		StartedAt:     t0,
		Segments:      []normalizer.TranscriptSeg{{SpeakerName: "A", StartMS: 0, EndMS: 1000, Text: "hi"}},
	}, false)
	if err != nil || res1.Action != "created" || res1.Record.KBExternalRev != 1 {
		t.Fatalf("initial upsert failed: %+v, err=%v", res1, err)
	}

	// Upgrade via Official API providing both sharing_id and record_file_id
	res2, err := st.UpsertMeetingImport(ctx, "eng", normalizer.CanonicalMeetingPayload{
		SourceChannel: normalizer.ChannelEnterpriseAPI,
		QualityRank:   normalizer.QualityOfficialAPI,
		ExternalIDs:   normalizer.ExternalIDSet{SharingID: "cw_100", RecordFileID: "rec_900"},
		Title:         "周例会",
		StartedAt:     t0,
		Segments:      []normalizer.TranscriptSeg{{SpeakerName: "张三", StartMS: 0, EndMS: 1200, Text: "大家好"}},
	}, false)
	if err != nil || res2.Action != "upgraded" || res2.Record.ID != res1.Record.ID || res2.Record.KBExternalRev != 2 {
		t.Fatalf("upgrade failed: %+v, err=%v", res2, err)
	}

	// Lookup by record_file_id alias finds the same record
	found, err := st.FindMeetingByAlias(ctx, "eng", "", "rec_900", "")
	if err != nil || found.ID != res1.Record.ID {
		t.Fatalf("alias lookup by record_file_id failed: %+v, err=%v", found, err)
	}

	// Downgrade blocked
	if _, err := st.UpsertMeetingImport(ctx, "eng", normalizer.CanonicalMeetingPayload{
		SourceChannel: normalizer.ChannelFileImport,
		QualityRank:   normalizer.QualityPDFOrPlainText,
		ExternalIDs:   normalizer.ExternalIDSet{RecordFileID: "rec_900"},
		Title:         "周例会",
		StartedAt:     t0,
	}, false); !errors.Is(err, normalizer.ErrDowngradeBlocked) {
		t.Fatalf("expected ErrDowngradeBlocked, got %v", err)
	}

	// 4. Webhook trace_id dedupe
	ins1, err := st.RecordWebhookEvent(ctx, "trace_abc", "recording.completed")
	if err != nil || !ins1 {
		t.Fatalf("first webhook record should insert: ins=%v err=%v", ins1, err)
	}
	ins2, err := st.RecordWebhookEvent(ctx, "trace_abc", "recording.completed")
	if err != nil || ins2 {
		t.Fatalf("duplicate webhook record must be ignored: ins=%v err=%v", ins2, err)
	}

	// 5. Chunked upload assembly
	sess, err := st.InitUploadSession(ctx, "eng", "meeting.docx", 2, 10, normalizer.ConsentMeta{
		ConsentAck: true, ConsentMode: normalizer.ConsentModeExplicitBanner, RetentionPolicy: normalizer.RetentionKeep,
	})
	if err != nil {
		t.Fatalf("InitUploadSession failed: %v", err)
	}
	if _, err := st.PutUploadChunk(ctx, sess.ID, 1, []byte("WORLD")); err != nil {
		t.Fatalf("PutUploadChunk 1 failed: %v", err)
	}
	if _, err := st.PutUploadChunk(ctx, sess.ID, 0, []byte("HELLO")); err != nil {
		t.Fatalf("PutUploadChunk 0 failed: %v", err)
	}
	_, data, err := st.CompleteUploadSession(ctx, sess.ID)
	if err != nil || string(data) != "HELLOWORLD" {
		t.Fatalf("CompleteUploadSession failed: data=%q err=%v", string(data), err)
	}

	// 6. Reload from JSON file verifies atomic persistence
	st2, err := NewMemoryStore(jsonFile)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	reloaded, err := st2.GetMeetingImport(ctx, res1.Record.ID)
	if err != nil || reloaded.RecordFileID != "rec_900" {
		t.Fatalf("reloaded meeting mismatch: %+v, err=%v", reloaded, err)
	}
}
