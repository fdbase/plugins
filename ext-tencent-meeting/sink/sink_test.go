package sink

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
)

func sampleMeetingPayload(space string, rank normalizer.SourceQualityRank, recID string) normalizer.CanonicalMeetingPayload {
	started := time.Date(2026, 4, 15, 9, 30, 0, 0, time.UTC)
	return normalizer.CanonicalMeetingPayload{
		SchemaVersion: normalizer.SchemaVersionV1,
		SpaceSlug:     space,
		SourceChannel: normalizer.ChannelEnterpriseAPI,
		QualityRank:   rank,
		ExternalIDs: normalizer.ExternalIDSet{
			MeetingID:    "mid-1001",
			MeetingCode:  "123-456-789",
			RecordFileID: recID,
			SharingID:    "share-abc",
		},
		Title:      "Product Roadmap Sync",
		StartedAt:  started,
		DurationMS: 3612000,
		Participants: []normalizer.Participant{
			{UserID: "u_alice", Name: "Alice", Role: "host"},
			{UserID: "bob@example.com", Name: "Bob", Role: "attendee"},
		},
		AISummary: &normalizer.AISummary{
			Overview: "Aligned on Q2 ext-tencent-meeting deliverables.",
			Keywords: []string{"FDBase", "Tencent Meeting"},
			SpeakerSummaries: []normalizer.SpeakerSummary{
				{SpeakerName: "Alice", Summary: "Presented rollout schedule."},
			},
			ActionItems: []normalizer.ActionItem{
				{Title: "Ship dual sinks", Assignee: "Bob", DueDate: "2026-04-20", Status: "open"},
			},
		},
		Segments: []normalizer.TranscriptSeg{
			{StartMS: 1200, EndMS: 4500, SpeakerName: "Alice", Text: "Good morning everyone."},
			{StartMS: 5000, EndMS: 9200, SpeakerName: "Bob", Text: "Let's review the milestones."},
		},
		ConsentMeta: normalizer.ConsentMeta{
			ConsentAck:      true,
			ConsentMode:     normalizer.ConsentModeAnnouncedNotice,
			RetentionPolicy: normalizer.RetentionKeep,
		},
		SourcePerms: normalizer.SourcePermissions{
			DownloadAllowed: true,
			AccessLevel:     "enterprise",
		},
	}
}

func TestVFSMirrorWriteAndOptimisticConcurrency(t *testing.T) {
	const testPAT = "fdb_pat_super_secret_vfs_001"

	var (
		mu          sync.Mutex
		putCount    int
		getCount    int
		storedPath  string
		storedBody  string
		storedSHA   string
		lastAuthHdr string
		lastMethod  string
		lastURLPath string
		lastReqJSON map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		lastAuthHdr = r.Header.Get("Authorization")
		lastMethod = r.Method
		lastURLPath = r.URL.Path

		if r.URL.Path != "/api/v1/spaces/eng/file" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testPAT {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		if r.Method == http.MethodGet {
			getCount++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rel_path": storedPath,
				"content":  storedBody,
				"sha256":   storedSHA,
			})
			return
		}

		if r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		putCount++

		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		lastReqJSON = req

		expSHA, _ := req["expected_sha256"].(string)
		if storedSHA != "" && expSHA != storedSHA {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"sha256 mismatch"}`))
			return
		}

		content, _ := req["content"].(string)
		relPath, _ := req["path"].(string)
		sum := sha256.Sum256([]byte(content))
		storedPath = relPath
		storedBody = content
		storedSHA = hex.EncodeToString(sum[:])

		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":       "file.md",
			"rel_path":   storedPath,
			"is_dir":     false,
			"size_bytes": len(content),
			"mime_type":  "text/markdown",
			"sha256":     storedSHA,
			"updated_at": time.Now().UTC().Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	mirror, err := NewVFSMirror(VFSMirrorConfig{APIBaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewVFSMirror: %v", err)
	}

	payload := sampleMeetingPayload("eng", normalizer.QualityDocxOrSubtitle, "rec_001")
	if err := normalizer.NormalizePayload(&payload, "eng"); err != nil {
		t.Fatalf("NormalizePayload: %v", err)
	}

	// 1. Disabled toggle performs zero HTTP calls.
	skippedRes, err := mirror.Mirror(context.Background(), &payload, VFSMirrorOptions{
		Enabled:   false,
		SpaceSlug: "eng",
		FDBasePAT: testPAT,
	})
	if err != nil {
		t.Fatalf("disabled Mirror error: %v", err)
	}
	if !skippedRes.Skipped || putCount != 0 {
		t.Fatalf("expected skipped no-op, got res=%+v putCount=%d", skippedRes, putCount)
	}

	// 2. Initial write verifies singular /file, Bearer auth, deterministic path, YAML frontmatter, untrusted fence.
	res1, err := mirror.Mirror(context.Background(), &payload, VFSMirrorOptions{
		Enabled:   true,
		SpaceSlug: "eng",
		FDBasePAT: testPAT,
	})
	if err != nil {
		t.Fatalf("initial Mirror: %v", err)
	}
	wantPath := "meetings/tencent/2026-04/20260415-product-roadmap-sync.md"
	if res1.RelPath != wantPath {
		t.Fatalf("expected deterministic path %q, got %q", wantPath, res1.RelPath)
	}
	if lastMethod != http.MethodPut || lastURLPath != "/api/v1/spaces/eng/file" {
		t.Fatalf("expected PUT /api/v1/spaces/eng/file, got %s %s", lastMethod, lastURLPath)
	}
	if lastAuthHdr != "Bearer "+testPAT {
		t.Fatalf("expected Bearer auth header, got %q", lastAuthHdr)
	}
	if gotPath, _ := lastReqJSON["path"].(string); gotPath != wantPath {
		t.Fatalf("JSON body path=%q, want %q", gotPath, wantPath)
	}
	gotContent, _ := lastReqJSON["content"].(string)
	if !strings.HasPrefix(gotContent, "---\n") || !strings.Contains(gotContent, "```untrusted_meeting_transcript\n") {
		t.Fatalf("expected YAML frontmatter + untrusted transcript fence in content, got:\n%s", gotContent)
	}

	// 3. Monotonic upgrade with stale expected_sha256 without RetryOnConflict -> ErrVFSConflict.
	payload.QualityRank = normalizer.QualityOfficialAPI
	payload.AISummary.Overview = "Upgraded official enterprise AI summary."
	_, err = mirror.Mirror(context.Background(), &payload, VFSMirrorOptions{
		Enabled:        true,
		SpaceSlug:      "eng",
		FDBasePAT:      testPAT,
		RelPath:        res1.RelPath,
		ExpectedSHA256: "stale_sha256_value",
	})
	if !errors.Is(err, ErrVFSConflict) {
		t.Fatalf("expected ErrVFSConflict on stale sha256, got %v", err)
	}

	// 4. RetryOnConflict recovers from HTTP 409 via GET + PUT with latest expected_sha256.
	res2, err := mirror.Mirror(context.Background(), &payload, VFSMirrorOptions{
		Enabled:         true,
		SpaceSlug:       "eng",
		FDBasePAT:       testPAT,
		RelPath:         res1.RelPath,
		ExpectedSHA256:  "stale_sha256_value",
		RetryOnConflict: true,
	})
	if err != nil {
		t.Fatalf("RetryOnConflict Mirror failed: %v", err)
	}
	if res2.SHA256 == "" || res2.SHA256 == res1.SHA256 {
		t.Fatalf("expected updated sha256 after upgrade, got old=%q new=%q", res1.SHA256, res2.SHA256)
	}
	if getCount != 1 {
		t.Fatalf("expected 1 GET for conflict recovery, got %d", getCount)
	}
	if gotExp, _ := lastReqJSON["expected_sha256"].(string); gotExp != res1.SHA256 {
		t.Fatalf("expected retry PUT to send expected_sha256=%q, got %q", res1.SHA256, gotExp)
	}
}

func TestMeetingsSinkHardValidationsAndIngest(t *testing.T) {
	const testPAT = "fdb_pat_meetings_secret_42"

	var (
		mu             sync.Mutex
		httpCalls      int32
		createRawJSON  map[string]any
		enhanceCalled  bool
		attachFilename string
		attachKind     string
		attachSize     int
		audioFilename  string
		audioSize      int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&httpCalls, 1)
		if r.Header.Get("Authorization") != "Bearer "+testPAT {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/spaces/eng/meetings":
			raw, _ := io.ReadAll(r.Body)
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			createRawJSON = m
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(MeetingResponse{
				ID:        "mtg_fdb_99",
				SpaceSlug: "eng",
				Title:     fmt.Sprint(m["title"]),
				Source:    fmt.Sprint(m["source"]),
				Status:    "ready",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/meetings/mtg_fdb_99/enhance":
			mu.Lock()
			enhanceCalled = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(MeetingResponse{ID: "mtg_fdb_99", Status: "ready"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/meetings/mtg_fdb_99/attachments":
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f, hdr, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(f)
			_ = f.Close()
			mu.Lock()
			attachFilename = r.FormValue("filename")
			if attachFilename == "" && hdr != nil {
				attachFilename = hdr.Filename
			}
			attachKind = r.FormValue("kind")
			attachSize = len(data)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(MeetingAttachmentResponse{
				ID:        "att_1",
				MeetingID: "mtg_fdb_99",
				Filename:  attachFilename,
				SizeBytes: int64(len(data)),
				Kind:      attachKind,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/meetings/mtg_fdb_99/audio":
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f, hdr, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(f)
			_ = f.Close()
			mu.Lock()
			audioFilename = r.FormValue("filename")
			if audioFilename == "" && hdr != nil {
				audioFilename = hdr.Filename
			}
			audioSize = len(data)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(MeetingResponse{ID: "mtg_fdb_99", Status: "ready"})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ms, err := NewMeetingsSink(MeetingsSinkConfig{APIBaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewMeetingsSink: %v", err)
	}

	// Hard validation negative tests (ALL must fail BEFORE making any HTTP call!).
	basePayload := sampleMeetingPayload("eng", normalizer.QualityOfficialAPI, "rec_hard")
	_ = normalizer.NormalizePayload(&basePayload, "eng")

	t.Run("reject_invalid_source", func(t *testing.T) {
		p := basePayload
		_, err := ms.Ingest(context.Background(), &p, MeetingsIngestOptions{
			Enabled:   true,
			SpaceSlug: "eng",
			FDBasePAT: testPAT,
			Source:    "bogus_source",
		})
		if err == nil || !strings.Contains(err.Error(), "bogus_source") {
			t.Fatalf("expected source rejection for bogus_source, got %v", err)
		}
	})

	t.Run("reject_consent_ack_false", func(t *testing.T) {
		p := basePayload
		p.ConsentMeta.ConsentAck = false
		_, err := ms.Ingest(context.Background(), &p, MeetingsIngestOptions{
			Enabled:   true,
			SpaceSlug: "eng",
			FDBasePAT: testPAT,
		})
		if err == nil || !strings.Contains(err.Error(), "consent_ack") {
			t.Fatalf("expected consent_ack rejection, got %v", err)
		}
	})

	t.Run("reject_consent_mode_none_for_audio_capture", func(t *testing.T) {
		p := basePayload
		p.SourceChannel = normalizer.ChannelDesktopDualTrack
		p.ConsentMeta.ConsentMode = normalizer.ConsentModeNone
		_, err := ms.Ingest(context.Background(), &p, MeetingsIngestOptions{
			Enabled:   true,
			SpaceSlug: "eng",
			FDBasePAT: testPAT,
		})
		if err == nil || !strings.Contains(err.Error(), "none") {
			t.Fatalf("expected consent_mode none audio rejection, got %v", err)
		}
	})

	t.Run("reject_invalid_retention_policy", func(t *testing.T) {
		p := basePayload
		p.ConsentMeta.RetentionPolicy = "forever"
		_, err := ms.Ingest(context.Background(), &p, MeetingsIngestOptions{
			Enabled:   true,
			SpaceSlug: "eng",
			FDBasePAT: testPAT,
		})
		if err == nil || !strings.Contains(err.Error(), "retention_policy") {
			t.Fatalf("expected retention_policy rejection, got %v", err)
		}
	})

	t.Run("reject_oversized_attachment_over_32mib", func(t *testing.T) {
		p := basePayload
		bigAtt := make([]byte, MaxMeetingAttachmentBytes+1)
		_, err := ms.Ingest(context.Background(), &p, MeetingsIngestOptions{
			Enabled:   true,
			SpaceSlug: "eng",
			FDBasePAT: testPAT,
			Attachments: []MeetingAttachmentUpload{
				{Filename: "huge.pdf", MIMEType: "application/pdf", Data: bigAtt},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "32 MiB") {
			t.Fatalf("expected 32 MiB attachment cap rejection, got %v", err)
		}
	})

	t.Run("reject_oversized_audio_over_64mib", func(t *testing.T) {
		p := basePayload
		bigAudio := make([]byte, MaxMeetingAudioBytes+1)
		_, err := ms.Ingest(context.Background(), &p, MeetingsIngestOptions{
			Enabled:   true,
			SpaceSlug: "eng",
			FDBasePAT: testPAT,
			Audio: &MeetingAudioUpload{
				Filename: "huge.ogg",
				MIMEType: "audio/ogg",
				Data:     bigAudio,
			},
		})
		if err == nil || !strings.Contains(err.Error(), "64 MiB") {
			t.Fatalf("expected 64 MiB audio cap rejection, got %v", err)
		}
	})

	if got := atomic.LoadInt32(&httpCalls); got != 0 {
		t.Fatalf("negative validation tests must not make HTTP calls, got %d", got)
	}

	// Positive test: valid ingest with follow-up audio + attachment + enhance.
	res, err := ms.Ingest(context.Background(), &basePayload, MeetingsIngestOptions{
		Enabled:     true,
		SpaceSlug:   "eng",
		FDBasePAT:   testPAT,
		TemplateKey: "weekly",
		AutoEnhance: true,
		Attachments: []MeetingAttachmentUpload{
			{Filename: "slides.pdf", MIMEType: "application/pdf", Kind: "slides", Data: []byte("%PDF-1.7 mock")},
		},
		Audio: &MeetingAudioUpload{
			Filename: "slim.ogg",
			MIMEType: "audio/ogg",
			Data:     []byte("OggS-mock-opus"),
		},
	})
	if err != nil {
		t.Fatalf("valid MeetingsSink.Ingest failed: %v", err)
	}
	if res.Meeting == nil || res.Meeting.ID != "mtg_fdb_99" || !res.Enhanced || !res.AudioSynced || len(res.Attachments) != 1 {
		t.Fatalf("unexpected ingest result: %+v", res)
	}

	// Verify exact JSON body sent to POST /api/v1/spaces/{slug}/meetings.
	mu.Lock()
	defer mu.Unlock()
	if createRawJSON["source"] != MeetingSourceTencentMeeting {
		t.Fatalf("expected source=%q, got %v", MeetingSourceTencentMeeting, createRawJSON["source"])
	}
	if createRawJSON["format"] != "json" {
		t.Fatalf("expected format=json, got %v", createRawJSON["format"])
	}
	if createRawJSON["consent_ack"] != true {
		t.Fatalf("expected consent_ack=true, got %v", createRawJSON["consent_ack"])
	}
	if createRawJSON["consent_mode"] != normalizer.ConsentModeAnnouncedNotice {
		t.Fatalf("expected consent_mode=announced_notice, got %v", createRawJSON["consent_mode"])
	}
	if createRawJSON["retention_policy"] != normalizer.RetentionKeep {
		t.Fatalf("expected retention_policy=keep, got %v", createRawJSON["retention_policy"])
	}
	vpVal, vpExists := createRawJSON["enable_cross_meeting_voiceprint"]
	if !vpExists || vpVal != false {
		t.Fatalf("PIPL REDLINE VIOLATION: enable_cross_meeting_voiceprint must be explicitly false, exists=%v val=%v", vpExists, vpVal)
	}

	// Verify transcript_raw JSON contains millisecond segments.
	rawTranscript, _ := createRawJSON["transcript_raw"].(string)
	var parsedT meetingsTranscriptJSON
	if err := json.Unmarshal([]byte(rawTranscript), &parsedT); err != nil {
		t.Fatalf("transcript_raw invalid json: %v", err)
	}
	if len(parsedT.Segments) != 2 || parsedT.Segments[0].StartMS != 1200 || parsedT.Segments[0].EndMS != 4500 || parsedT.Segments[0].SpeakerName != "Alice" {
		t.Fatalf("unexpected transcript_raw segments: %+v", parsedT)
	}

	// Verify user_notes_md has Tencent Meeting metadata comment + AI summary.
	notesMD, _ := createRawJSON["user_notes_md"].(string)
	if !strings.HasPrefix(notesMD, "<!-- source: tencent_meeting") || !strings.Contains(notesMD, "Aligned on Q2 ext-tencent-meeting deliverables.") {
		t.Fatalf("unexpected user_notes_md:\n%s", notesMD)
	}

	// Verify follow-up calls.
	if !enhanceCalled || attachFilename != "slides.pdf" || attachKind != "slides" || attachSize == 0 || audioFilename != "slim.ogg" || audioSize == 0 {
		t.Fatalf("follow-up calls mismatch: enhance=%v att=%s/%s/%d audio=%s/%d", enhanceCalled, attachFilename, attachKind, attachSize, audioFilename, audioSize)
	}

	// Verify file_import channel maps source -> "upload".
	filePayload := basePayload
	filePayload.SourceChannel = normalizer.ChannelFileImport
	src, err := ValidateMeetingsIngest(&filePayload, MeetingsIngestOptions{Enabled: true})
	if err != nil || src != MeetingSourceUpload {
		t.Fatalf("expected file_import -> upload, got src=%q err=%v", src, err)
	}
}

func TestMeetingsSinkNativeTencentMeetingAndLegacyFallback(t *testing.T) {
	const testPAT = "fdb_pat_fallback_secret_99"

	basePayload := sampleMeetingPayload("eng", normalizer.QualityOfficialAPI, "rec_fb")
	_ = normalizer.NormalizePayload(&basePayload, "eng")

	t.Run("native_tencent_meeting_success", func(t *testing.T) {
		var seenSources []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			seenSources = append(seenSources, fmt.Sprint(body["source"]))
			if body["consent_ack"] != true || body["enable_cross_meeting_voiceprint"] != false {
				http.Error(w, "pipl lock violated", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(MeetingResponse{
				ID:     "mtg_native_1",
				Source: fmt.Sprint(body["source"]),
				Status: "ready",
			})
		}))
		defer srv.Close()

		ms, err := NewMeetingsSink(MeetingsSinkConfig{APIBaseURL: srv.URL})
		if err != nil {
			t.Fatalf("NewMeetingsSink: %v", err)
		}
		res, err := ms.Ingest(context.Background(), &basePayload, MeetingsIngestOptions{
			Enabled:   true,
			SpaceSlug: "eng",
			FDBasePAT: testPAT,
		})
		if err != nil {
			t.Fatalf("native Ingest failed: %v", err)
		}
		if len(seenSources) != 1 || seenSources[0] != MeetingSourceTencentMeeting {
			t.Fatalf("expected single POST with source=%q, got %v", MeetingSourceTencentMeeting, seenSources)
		}
		if res.Meeting == nil || res.Meeting.ID != "mtg_native_1" || res.Meeting.Source != MeetingSourceTencentMeeting {
			t.Fatalf("unexpected native meeting response: %+v", res.Meeting)
		}
	})

	t.Run("legacy_host_400_falls_back_to_im_import", func(t *testing.T) {
		var (
			mu       sync.Mutex
			requests []map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			requests = append(requests, body)
			mu.Unlock()

			src := fmt.Sprint(body["source"])
			if src == MeetingSourceTencentMeeting {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"meetings: invalid input: unsupported source \"tencent_meeting\""}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(MeetingResponse{
				ID:     "mtg_legacy_1",
				Source: src,
				Status: "ready",
			})
		}))
		defer srv.Close()

		ms, err := NewMeetingsSink(MeetingsSinkConfig{APIBaseURL: srv.URL})
		if err != nil {
			t.Fatalf("NewMeetingsSink: %v", err)
		}
		res, err := ms.Ingest(context.Background(), &basePayload, MeetingsIngestOptions{
			Enabled:   true,
			SpaceSlug: "eng",
			FDBasePAT: testPAT,
		})
		if err != nil {
			t.Fatalf("legacy fallback Ingest failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requests) != 2 {
			t.Fatalf("expected 2 POST attempts (tencent_meeting -> im_import), got %d", len(requests))
		}
		if requests[0]["source"] != MeetingSourceTencentMeeting || requests[1]["source"] != MeetingSourceIMImport {
			t.Fatalf("expected source sequence [%s, %s], got [%v, %v]",
				MeetingSourceTencentMeeting, MeetingSourceIMImport, requests[0]["source"], requests[1]["source"])
		}
		if requests[1]["consent_ack"] != true || requests[1]["enable_cross_meeting_voiceprint"] != false {
			t.Fatalf("PIPL hard locks violated on fallback retry: %+v", requests[1])
		}
		if res.Meeting == nil || res.Meeting.ID != "mtg_legacy_1" || res.Meeting.Source != MeetingSourceIMImport {
			t.Fatalf("unexpected fallback meeting response: %+v", res.Meeting)
		}
	})

	t.Run("unrelated_400_does_not_retry", func(t *testing.T) {
		var attempts int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&attempts, 1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"meetings: invalid input: title is required"}`))
		}))
		defer srv.Close()

		ms, err := NewMeetingsSink(MeetingsSinkConfig{APIBaseURL: srv.URL})
		if err != nil {
			t.Fatalf("NewMeetingsSink: %v", err)
		}
		_, err = ms.Ingest(context.Background(), &basePayload, MeetingsIngestOptions{
			Enabled:   true,
			SpaceSlug: "eng",
			FDBasePAT: testPAT,
		})
		if err == nil {
			t.Fatalf("expected error on unrelated 400")
		}
		if got := atomic.LoadInt32(&attempts); got != 1 {
			t.Fatalf("expected 1 attempt without fallback on unrelated 400, got %d", got)
		}
	})
}

func TestKBConnectorSyncDeltaPaginationAndRevBumping(t *testing.T) {
	st, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	const totalMeetings = 105
	for i := 0; i < totalMeetings; i++ {
		p := sampleMeetingPayload("eng", normalizer.QualityDocxOrSubtitle, fmt.Sprintf("rec_%03d", i))
		p.ExternalIDs.SharingID = fmt.Sprintf("share_%03d", i)
		p.ExternalIDs.MeetingID = fmt.Sprintf("mid_%03d", i)
		p.Title = fmt.Sprintf("Weekly Sync %03d", i)
		p.StartedAt = time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Minute)
		if _, err := st.UpsertMeetingImport(ctx, "eng", p, false); err != nil {
			t.Fatalf("seed meeting %d: %v", i, err)
		}
	}

	conn := NewKBConnector(KBConnectorConfig{Store: st})

	// Request Limit=500 -> MUST clamp to 100 items per page!
	page1, err := conn.SyncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "eng",
		RootRef:   "default",
		Limit:     500,
	})
	if err != nil {
		t.Fatalf("SyncDelta page 1: %v", err)
	}
	if err := page1.Validate(); err != nil {
		t.Fatalf("page1.Validate: %v", err)
	}
	if len(page1.Items) != 100 || !page1.HasMore || page1.NextCursor == "" {
		t.Fatalf("expected 100 items + HasMore=true, got len=%d hasMore=%v cursor=%q", len(page1.Items), page1.HasMore, page1.NextCursor)
	}

	page2, err := conn.SyncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "eng",
		RootRef:   "default",
		Cursor:    page1.NextCursor,
		Limit:     100,
	})
	if err != nil {
		t.Fatalf("SyncDelta page 2: %v", err)
	}
	if err := page2.Validate(); err != nil {
		t.Fatalf("page2.Validate: %v", err)
	}
	if len(page2.Items) != 5 || page2.HasMore || page2.NextCursor != "" {
		t.Fatalf("expected 5 items + HasMore=false, got len=%d hasMore=%v cursor=%q", len(page2.Items), page2.HasMore, page2.NextCursor)
	}

	// Verify deterministic ExternalRev bump on monotonic upgrade (QualityDocxOrSubtitle -> QualityOfficialAPI).
	targetID := page1.Items[0].ExternalID
	revBefore := page1.Items[0].ExternalRev
	recBefore, err := st.GetMeetingImport(ctx, targetID)
	if err != nil {
		t.Fatalf("GetMeetingImport: %v", err)
	}

	upgraded := recBefore.Payload
	upgraded.QualityRank = normalizer.QualityOfficialAPI
	upgraded.SourceChannel = normalizer.ChannelEnterpriseAPI
	upgraded.AISummary = &normalizer.AISummary{Overview: "Official API high-precision summary"}
	if _, err := st.UpsertMeetingImport(ctx, "eng", upgraded, false); err != nil {
		t.Fatalf("upgrade UpsertMeetingImport: %v", err)
	}

	afterDelta, err := conn.SyncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "eng",
		RootRef:   "default",
		Limit:     20,
	})
	if err != nil {
		t.Fatalf("SyncDelta after upgrade: %v", err)
	}
	var revAfter string
	for _, it := range afterDelta.Items {
		if it.ExternalID == targetID {
			revAfter = it.ExternalRev
			break
		}
	}
	if revAfter == "" || revAfter == revBefore || !strings.HasPrefix(revAfter, "v2-") {
		t.Fatalf("expected deterministic ExternalRev bump from %q to v2-..., got %q", revBefore, revAfter)
	}
}

func TestKBConnectorAttachment32MiBSuppression(t *testing.T) {
	st, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	p := sampleMeetingPayload("eng", normalizer.QualityOfficialAPI, "rec_media_32m")
	smallURL := "https://wemeet-1258344699.cos.ap-guangzhou.myqcloud.com/slides.pdf?v=1&access_token=should_strip"
	largeMP4URL := "https://meeting.tencent.com/cw/playback_large_mp4"
	ssrfURL := "http://169.254.169.254/latest/meta-data/"
	p.MediaRefs = []normalizer.MediaRef{
		{
			Kind:      "attachment",
			Name:      "../slides.pdf",
			StreamURL: smallURL,
			MIMEType:  "application/pdf",
			SizeBytes: 10 << 20, // 10 MiB <= 32 MiB -> keep StreamURL
		},
		{
			Kind:      "video",
			Name:      "full-recording.mp4",
			URI:       largeMP4URL,
			StreamURL: "https://wemeet-1258344699.cos.ap-guangzhou.myqcloud.com/full-recording.mp4",
			MIMEType:  "video/mp4",
			SizeBytes: 450 << 20, // 450 MiB > 32 MiB -> MUST omit StreamURL!
		},
		{
			Kind:      "attachment",
			Name:      "metadata.txt",
			StreamURL: ssrfURL,
			MIMEType:  "text/plain",
			SizeBytes: 1024, // SSRF host -> MUST NOT emit StreamURL!
		},
	}

	if _, err := st.UpsertMeetingImport(ctx, "eng", p, false); err != nil {
		t.Fatalf("UpsertMeetingImport: %v", err)
	}

	conn := NewKBConnector(KBConnectorConfig{Store: st})
	out, err := conn.SyncDelta(ctx, extsdk.ConnectorSyncDeltaInput{
		BindingID: "b1",
		SpaceSlug: "eng",
		RootRef:   "default",
	})
	if err != nil {
		t.Fatalf("SyncDelta: %v", err)
	}
	if err := out.Validate(); err != nil {
		t.Fatalf("ConnectorSyncDeltaOutput.Validate failed: %v", err)
	}
	if len(out.Items) != 1 {
		t.Fatalf("expected 1 delta item, got %d", len(out.Items))
	}
	item := out.Items[0]

	var foundSmall, foundLarge bool
	for _, att := range item.Attachments {
		if strings.Contains(att.StreamURL, "169.254.169.254") {
			t.Fatalf("SSRF URL leaked into StreamURL: %+v", att)
		}
		if strings.Contains(att.Filename, "..") {
			t.Fatalf("attachment filename traversal not sanitized: %q", att.Filename)
		}
		if att.Filename == "slides.pdf" {
			foundSmall = true
			if att.StreamURL == "" || strings.Contains(att.StreamURL, "should_strip") {
				t.Fatalf("expected clean StreamURL for <= 32 MiB attachment, got %q", att.StreamURL)
			}
		}
		if att.Filename == "full-recording.mp4" {
			foundLarge = true
			if att.StreamURL != "" {
				t.Fatalf("32 MiB CAP VIOLATION: >32 MiB recording MUST omit StreamURL, got %q", att.StreamURL)
			}
			if !strings.HasPrefix(att.URI, "fdb://eng/ext:ext-tencent-meeting/doc/") {
				t.Fatalf("expected fdb:// URI reference for >32 MiB recording, got %q", att.URI)
			}
		}
	}
	if !foundSmall || !foundLarge {
		t.Fatalf("expected both small and large attachment refs, got %+v", item.Attachments)
	}

	// Playback link MUST be preserved in Markdown body and Metadata!
	if !strings.Contains(item.ContentMarkdown, largeMP4URL) {
		t.Fatalf("expected large recording playback link in Markdown body:\n%s", item.ContentMarkdown)
	}
	largeMeta, ok := item.Metadata["large_media_refs"].([]map[string]any)
	if !ok || len(largeMeta) != 1 || largeMeta[0]["playback_url"] != largeMP4URL {
		t.Fatalf("expected large_media_refs metadata with playback_url, got %#v", item.Metadata["large_media_refs"])
	}
}

func TestKBConnectorResolveACLFailClosed(t *testing.T) {
	conn := NewKBConnector(KBConnectorConfig{})

	// 1. Mixed valid + dangerous/wildcard/unknown principals -> fail-closed drops all invalid/wildcards.
	out := conn.ResolveACL(context.Background(), extsdk.ConnectorResolveACLInput{
		BindingID: "b1",
		SpaceSlug: "eng",
		Config:    map[string]any{"tenant_key": "corp_001"},
		ExternalPrincipals: []string{
			"ext_user:wemeet:u_alice",
			"ext_dept:wemeet:d_eng",
			"email:Bob@Example.com",
			"*",
			"org:*",
			"public",
			"everyone",
			"ext_user:wemeet:*",
			"ext_user:feishu:ou_other",
			"email:not-an-email",
			"",
		},
	})
	if err := out.Validate(); err != nil {
		t.Fatalf("ResolveACL Validate failed: %v", err)
	}
	if len(out.Mappings) != 3 {
		t.Fatalf("fail-closed ACL expected exactly 3 valid mappings, got %d: %+v", len(out.Mappings), out.Mappings)
	}
	if out.Mappings[0].SubjectType != "user" || out.Mappings[0].ExternalID != "u_alice" || out.Mappings[0].TenantKey != "corp_001" {
		t.Fatalf("unexpected user mapping: %+v", out.Mappings[0])
	}
	if out.Mappings[1].SubjectType != "department" || out.Mappings[1].ExternalID != "d_eng" {
		t.Fatalf("unexpected dept mapping: %+v", out.Mappings[1])
	}
	if out.Mappings[2].Email != "bob@example.com" || out.Mappings[2].ExternalID != "bob@example.com" {
		t.Fatalf("unexpected email mapping: %+v", out.Mappings[2])
	}

	// 2. Empty principals -> empty non-nil slice (zero grants).
	emptyOut := conn.ResolveACL(context.Background(), extsdk.ConnectorResolveACLInput{
		BindingID: "b1",
		SpaceSlug: "eng",
	})
	if emptyOut.Mappings == nil || len(emptyOut.Mappings) != 0 {
		t.Fatalf("expected empty non-nil mappings, got %+v", emptyOut)
	}
}

func TestKBConnectorHealthProbeSearchResolveAndToolDispatch(t *testing.T) {
	st, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	p := sampleMeetingPayload("eng", normalizer.QualityOfficialAPI, "rec_search_1")
	up, err := st.UpsertMeetingImport(ctx, "eng", p, false)
	if err != nil {
		t.Fatalf("UpsertMeetingImport: %v", err)
	}

	conn := NewKBConnector(KBConnectorConfig{Store: st, WebhookActive: true})

	// 1. Wire tool.invoke dispatch for health_probe (reauth_required when enterprise secrets missing).
	probeArgs, _ := json.Marshal(extsdk.ConnectorHealthProbeInput{
		SpaceSlug: "eng",
		Config:    map[string]any{"auth_mode": "enterprise_aksk"},
		Secrets:   map[string]string{"secret_id": "only_id_secret"},
	})
	res, err := conn.HandleToolInvoke(ctx, extsdk.ToolInvocation{
		ToolName:  extsdk.ToolConnectorHealthProbe,
		Arguments: probeArgs,
	})
	if err != nil {
		t.Fatalf("HandleToolInvoke health_probe: %v", err)
	}
	var probeOut extsdk.ConnectorHealthProbeOutput
	_ = json.Unmarshal(res.Data, &probeOut)
	if probeOut.OK || !probeOut.ReauthRequired || probeOut.Status != extsdk.ConnectorStatusReauthRequired {
		t.Fatalf("expected reauth_required, got %+v", probeOut)
	}
	if strings.Contains(probeOut.Message, "only_id_secret") {
		t.Fatalf("health_probe leaked secret in message: %q", probeOut.Message)
	}

	// 2. Quota circuit breaker active (500246) -> unhealthy with RateLimitResetAt.
	until := time.Now().UTC().Add(30 * time.Minute)
	if err := st.SetQuotaBlockedUntil(ctx, "eng", until); err != nil {
		t.Fatalf("SetQuotaBlockedUntil: %v", err)
	}
	quotaOut := conn.HealthProbe(ctx, extsdk.ConnectorHealthProbeInput{SpaceSlug: "eng"})
	if quotaOut.OK || quotaOut.RateLimitResetAt == nil || !strings.Contains(quotaOut.Message, "500246") {
		t.Fatalf("expected 500246 quota circuit breaker status, got %+v", quotaOut)
	}

	// 3. fdb.search.provider -> returns fdb://eng/ext:ext-tencent-meeting/doc/<id>.
	searchRes, err := conn.HandleSearch(ctx, extsdk.Principal{
		UserID:     "u1",
		SpaceSlug:  "eng",
		SpaceRoles: map[string]string{"eng": "member"},
	}, extsdk.SearchQuery{Query: "Roadmap"})
	if err != nil {
		t.Fatalf("HandleSearch: %v", err)
	}
	wantURI := "fdb://eng/ext:ext-tencent-meeting/doc/" + up.Record.ID
	if len(searchRes.Hits) != 1 || searchRes.Hits[0].URI != wantURI {
		t.Fatalf("expected hit URI %q, got %+v", wantURI, searchRes.Hits)
	}

	// Cross-space search denied (fail-closed).
	otherSpaceRes, err := conn.HandleSearch(ctx, extsdk.Principal{
		UserID:     "u2",
		SpaceRoles: map[string]string{"sales": "member"},
	}, extsdk.SearchQuery{Query: "Roadmap", SpaceSlugs: []string{"eng"}})
	if err != nil || len(otherSpaceRes.Hits) != 0 {
		t.Fatalf("expected 0 hits for unauthorized space, got %+v err=%v", otherSpaceRes, err)
	}

	// 4. fdb.resource.resolver -> resolves canonical URI & rejects cross-space / wrong provider.
	resolved, err := conn.HandleResolve(ctx, extsdk.Principal{UserID: "u1", SpaceSlug: "eng"}, wantURI)
	if err != nil {
		t.Fatalf("HandleResolve: %v", err)
	}
	if resolved.URI != wantURI || resolved.Title != "Product Roadmap Sync" || resolved.SpaceSlug != "eng" {
		t.Fatalf("unexpected resolved resource: %+v", resolved)
	}

	if _, err := conn.HandleResolve(ctx, extsdk.Principal{UserID: "u1", SpaceSlug: "sales"}, wantURI); err == nil {
		t.Fatalf("expected cross-space HandleResolve to fail")
	}
	if _, err := conn.HandleResolve(ctx, extsdk.Principal{UserID: "u1"}, "fdb://eng/ext:other-plugin/doc/"+up.Record.ID); err == nil {
		t.Fatalf("expected wrong provider HandleResolve to fail")
	}

	// 5. Unknown connector tool returns CodeMethodNotFound.
	_, err = conn.HandleToolInvoke(ctx, extsdk.ToolInvocation{ToolName: "connector.unknown"})
	var rpcErr *wireclient.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != wireclient.CodeMethodNotFound {
		t.Fatalf("expected CodeMethodNotFound, got %v", err)
	}
}

func TestSinksSecretScrubbingOnHTTP500(t *testing.T) {
	const leakedPAT = "fdb_pat_TOP_SECRET_SHOULD_NEVER_LEAK_999"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		// Deliberately echo raw PAT, Authorization header, and Cookie in HTTP 500 response body.
		_, _ = fmt.Fprintf(w, "internal error processing Authorization: Bearer %s token=%s Cookie: sid=leak123", leakedPAT, leakedPAT)
	}))
	defer srv.Close()

	p := sampleMeetingPayload("eng", normalizer.QualityOfficialAPI, "rec_500")
	_ = normalizer.NormalizePayload(&p, "eng")

	// 1. VFSMirror HTTP 500 error scrubbing.
	vfs, err := NewVFSMirror(VFSMirrorConfig{APIBaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewVFSMirror: %v", err)
	}
	_, vfsErr := vfs.Mirror(context.Background(), &p, VFSMirrorOptions{
		Enabled:   true,
		SpaceSlug: "eng",
		FDBasePAT: leakedPAT,
	})
	if vfsErr == nil {
		t.Fatalf("expected HTTP 500 error from VFSMirror")
	}
	if strings.Contains(vfsErr.Error(), leakedPAT) || strings.Contains(vfsErr.Error(), "sid=leak123") {
		t.Fatalf("VFSMirror leaked secret on HTTP 500: %q", vfsErr.Error())
	}
	if !strings.Contains(vfsErr.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in VFSMirror error: %q", vfsErr.Error())
	}

	// 2. MeetingsSink HTTP 500 error scrubbing (Ingest, Enhance, Attachment, Audio).
	ms, err := NewMeetingsSink(MeetingsSinkConfig{APIBaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewMeetingsSink: %v", err)
	}

	_, mtgErr := ms.Ingest(context.Background(), &p, MeetingsIngestOptions{
		Enabled:   true,
		SpaceSlug: "eng",
		FDBasePAT: leakedPAT,
	})
	if mtgErr == nil {
		t.Fatalf("expected HTTP 500 error from MeetingsSink.Ingest")
	}
	if strings.Contains(mtgErr.Error(), leakedPAT) || strings.Contains(mtgErr.Error(), "sid=leak123") {
		t.Fatalf("MeetingsSink.Ingest leaked secret on HTTP 500: %q", mtgErr.Error())
	}
	if !strings.Contains(mtgErr.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in MeetingsSink.Ingest error: %q", mtgErr.Error())
	}

	_, enhErr := ms.EnhanceMeeting(context.Background(), "m1", leakedPAT, EnhanceMeetingRequest{TemplateKey: "general"})
	if enhErr == nil || strings.Contains(enhErr.Error(), leakedPAT) {
		t.Fatalf("EnhanceMeeting failed to scrub secret on HTTP 500: %v", enhErr)
	}

	_, attErr := ms.UploadAttachment(context.Background(), "m1", leakedPAT, MeetingAttachmentUpload{
		Filename: "notes.txt",
		MIMEType: "text/plain",
		Data:     []byte("hello"),
	})
	if attErr == nil || strings.Contains(attErr.Error(), leakedPAT) {
		t.Fatalf("UploadAttachment failed to scrub secret on HTTP 500: %v", attErr)
	}

	_, audErr := ms.UploadAudio(context.Background(), "m1", leakedPAT, MeetingAudioUpload{
		Filename: "rec.ogg",
		MIMEType: "audio/ogg",
		Data:     []byte("OggS"),
	})
	if audErr == nil || strings.Contains(audErr.Error(), leakedPAT) {
		t.Fatalf("UploadAudio failed to scrub secret on HTTP 500: %v", audErr)
	}
}
