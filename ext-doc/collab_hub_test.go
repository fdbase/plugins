package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func waitRoomCondition(t *testing.T, hub *CollabHub, roomID, desc string, timeout time.Duration, pred func(CollabRoomStatus) bool) CollabRoomStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		st := hub.RoomStatus(roomID)
		if pred(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for room %q condition (%s); last status=%+v", roomID, desc, st)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func roomHasMember(st CollabRoomStatus, clientID string) bool {
	for _, m := range st.Members {
		if m.ClientID == clientID {
			return true
		}
	}
	return false
}

func makeSyncFrame(sub uint64, payload []byte) []byte {
	return BuildYProtocolFrame(YMsgSync, &sub, payload)
}

func makeAwarenessFrame(payload []byte) []byte {
	return BuildYProtocolFrame(YMsgAwareness, nil, payload)
}

func TestYProtocolFrameParserAndVarUint(t *testing.T) {
	// Multi-byte varuint round-trip
	for _, want := range []uint64{0, 1, 2, 127, 128, 16384, 1<<21 + 42} {
		enc := EncodeVarUint(nil, want)
		got, n, err := DecodeVarUint(enc)
		if err != nil || n != len(enc) || got != want {
			t.Fatalf("varuint(%d): got (%d, %d, %v)", want, got, n, err)
		}
	}

	// Truncated / overflow varuint must fail closed
	if _, _, err := DecodeVarUint([]byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x01}); !errors.Is(err, ErrFrameMalformed) {
		t.Fatalf("expected ErrFrameMalformed on overflow varuint, got %v", err)
	}
	if _, _, err := DecodeVarUint([]byte{0x81}); !errors.Is(err, ErrFrameMalformed) {
		t.Fatalf("expected ErrFrameMalformed on truncated varuint, got %v", err)
	}

	// Valid Sync Step1 / Step2 / Update / Awareness / QueryAwareness
	step1 := makeSyncFrame(YSyncStep1, []byte{0x01, 0x00})
	p1, err := ParseYProtocolFrame(step1)
	if err != nil || p1.MsgType != YMsgSync || !p1.HasSyncSub || p1.SyncSub != YSyncStep1 || p1.IsWriteFrame() {
		t.Fatalf("unexpected Step1 parse: %+v err=%v", p1, err)
	}

	step2 := makeSyncFrame(YSyncStep2, []byte{0xaa, 0xbb})
	p2, err := ParseYProtocolFrame(step2)
	if err != nil || p2.MsgType != YMsgSync || p2.SyncSub != YSyncStep2 || !p2.IsWriteFrame() {
		t.Fatalf("unexpected Step2 parse: %+v err=%v", p2, err)
	}

	upd := makeSyncFrame(YSyncUpdate, []byte{0xde, 0xad, 0xbe, 0xef})
	pu, err := ParseYProtocolFrame(upd)
	if err != nil || pu.MsgType != YMsgSync || pu.SyncSub != YSyncUpdate || !pu.IsWriteFrame() {
		t.Fatalf("unexpected Update parse: %+v err=%v", pu, err)
	}

	aw := makeAwarenessFrame([]byte(`{"cursor":42}`))
	pa, err := ParseYProtocolFrame(aw)
	if err != nil || pa.MsgType != YMsgAwareness || pa.HasSyncSub || pa.IsWriteFrame() {
		t.Fatalf("unexpected Awareness parse: %+v err=%v", pa, err)
	}

	// Empty, truncated sync, and > 2 MiB frames fail cleanly
	if _, err := ParseYProtocolFrame(nil); !errors.Is(err, ErrFrameEmpty) {
		t.Fatalf("expected ErrFrameEmpty, got %v", err)
	}
	if _, err := ParseYProtocolFrame([]byte{0x00}); !errors.Is(err, ErrFrameMalformed) {
		t.Fatalf("expected ErrFrameMalformed for truncated sync frame, got %v", err)
	}
	oversized := make([]byte, MaxCollabFrameBytes+1)
	oversized[0] = byte(YMsgSync)
	oversized[1] = byte(YSyncUpdate)
	if _, err := ParseYProtocolFrame(oversized); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge, got %v", err)
	}
}

func TestCollabHub_ConcurrentBroadcastAndAwarenessRace(t *testing.T) {
	hub := NewCollabHub(CollabHubConfig{
		IdleTimeout:        2 * time.Second,
		MaxBufferedUpdates: 128,
		MemberSendBuffer:   256,
	})
	defer hub.Close()

	const (
		roomID       = "room_concurrent"
		numEditors   = 5
		numViewers   = 2
		msgsPerActor = 12
	)

	type actor struct {
		sess *CollabSession
		role CollabRole
	}
	actors := make([]actor, 0, numEditors+numViewers)

	for i := 0; i < numEditors; i++ {
		s, _, err := hub.Join(context.Background(), JoinParams{
			RoomID:      roomID,
			ClientID:    fmt.Sprintf("ed_%d", i),
			UserID:      fmt.Sprintf("usr_ed_%d", i),
			DisplayName: fmt.Sprintf("Editor %d", i),
			Role:        CollabRoleEditor,
		})
		if err != nil {
			t.Fatalf("join editor %d: %v", i, err)
		}
		actors = append(actors, actor{sess: s, role: CollabRoleEditor})
	}
	for i := 0; i < numViewers; i++ {
		s, _, err := hub.Join(context.Background(), JoinParams{
			RoomID:      roomID,
			ClientID:    fmt.Sprintf("vw_%d", i),
			UserID:      fmt.Sprintf("usr_vw_%d", i),
			DisplayName: fmt.Sprintf("Viewer %d", i),
			Role:        CollabRoleViewer,
		})
		if err != nil {
			t.Fatalf("join viewer %d: %v", i, err)
		}
		actors = append(actors, actor{sess: s, role: CollabRoleViewer})
	}

	// Drain initial join-trigger frames before running concurrent broadcast wave.
	for _, a := range actors {
		a.sess.DrainOutbound(64)
	}

	var (
		wg            sync.WaitGroup
		syncReceived  atomic.Int64
		awareReceived atomic.Int64
		stopReaders   = make(chan struct{})
	)

	// Start concurrent readers for every participant with a ready barrier.
	var (
		readerWG    sync.WaitGroup
		readersInit sync.WaitGroup
	)
	for _, a := range actors {
		a := a
		readerWG.Add(1)
		readersInit.Add(1)
		go func() {
			defer readerWG.Done()
			readersInit.Done()
			drainAll := func() {
				for {
					rem := a.sess.DrainOutbound(256)
					if len(rem) == 0 {
						return
					}
					for _, frame := range rem {
						if pf, err := ParseYProtocolFrame(frame); err == nil {
							if pf.MsgType == YMsgSync && pf.SyncSub == YSyncUpdate {
								syncReceived.Add(1)
							} else if pf.MsgType == YMsgAwareness {
								awareReceived.Add(1)
							}
						}
					}
				}
			}
			for {
				select {
				case <-stopReaders:
					drainAll()
					return
				case frame := <-a.sess.SendChan():
					pf, err := ParseYProtocolFrame(frame)
					if err != nil {
						t.Errorf("received malformed frame: %v", err)
						continue
					}
					if pf.MsgType == YMsgSync && pf.SyncSub == YSyncUpdate {
						syncReceived.Add(1)
					} else if pf.MsgType == YMsgAwareness {
						awareReceived.Add(1)
					}
				}
			}
		}()
	}
	readersInit.Wait()

	// Concurrent writers: 5 editors send Sync Updates + Awareness; 2 viewers send Awareness + illegal Sync Updates.
	var viewerRejections atomic.Int64
	for idx, a := range actors {
		idx, a := idx, a
		wg.Add(1)
		go func() {
			defer wg.Done()
			for m := 0; m < msgsPerActor; m++ {
				awFrame := makeAwarenessFrame([]byte(fmt.Sprintf(`{"client":"%s","seq":%d}`, a.sess.ClientID(), m)))
				if _, _, err := hub.ProcessFrame(roomID, a.sess.ClientID(), awFrame); err != nil {
					t.Errorf("awareness failed for %s: %v", a.sess.ClientID(), err)
				}
				updFrame := makeSyncFrame(YSyncUpdate, []byte(fmt.Sprintf("opaque-crdt-ed%d-%d", idx, m)))
				_, _, err := hub.ProcessFrame(roomID, a.sess.ClientID(), updFrame)
				if a.role == CollabRoleViewer {
					if !errors.Is(err, ErrViewerWriteForbidden) {
						t.Errorf("expected ErrViewerWriteForbidden for viewer %s, got %v", a.sess.ClientID(), err)
					} else {
						viewerRejections.Add(1)
					}
				} else if err != nil {
					t.Errorf("editor sync update failed: %v", err)
				}
			}
		}()
	}

	wg.Wait()
	// All ProcessFrame calls have synchronously enqueued into member channels; stop and drain deterministically.
	close(stopReaders)
	readerWG.Wait()

	wantSync := int64(numEditors * msgsPerActor * (len(actors) - 1))
	wantAware := int64(len(actors) * msgsPerActor * (len(actors) - 1))
	wantRejects := int64(numViewers * msgsPerActor)

	if syncReceived.Load() != wantSync {
		t.Fatalf("expected %d Sync Update deliveries, got %d", wantSync, syncReceived.Load())
	}
	if awareReceived.Load() != wantAware {
		t.Fatalf("expected %d Awareness deliveries, got %d", wantAware, awareReceived.Load())
	}
	if viewerRejections.Load() != wantRejects {
		t.Fatalf("expected %d viewer write rejections, got %d", wantRejects, viewerRejections.Load())
	}

	status := hub.RoomStatus(roomID)
	if status.State != CollabStateHot || status.MemberCount != len(actors) {
		t.Fatalf("unexpected room status: %+v", status)
	}
	if status.UpdateSeq != uint64(numEditors*msgsPerActor) {
		t.Fatalf("expected update_seq=%d, got %d", numEditors*msgsPerActor, status.UpdateSeq)
	}
	if status.RejectedWrites != uint64(wantRejects) {
		t.Fatalf("expected rejected_writes=%d, got %d", wantRejects, status.RejectedWrites)
	}
}

func TestCollabWS_MultiClientRelayViewerGuardOversizedAndRevoke(t *testing.T) {
	var (
		deniedCount atomic.Int32
		revokedBob  atomic.Bool
	)
	p, err := NewPlugin(PluginConfig{
		CollabIdleTimeout: 120 * time.Millisecond,
		CollabRevokeChecker: func(_ context.Context, _ string, userID string) (bool, CollabRole) {
			if userID == "usr_bob" && revokedBob.Load() {
				return false, CollabRoleViewer
			}
			return true, ""
		},
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	defer func() { _ = p.Close() }()
	p.CollabHub().cfg.RevocationCheckInterval = 40 * time.Millisecond
	p.CollabHub().cfg.OnPermissionDenied = func(_, _, _ string, _ ParsedYFrame) {
		deniedCount.Add(1)
	}

	srv := httptest.NewServer(p.HTTPHandlerWithPrincipal(func(r *http.Request) (extsdk.Principal, error) {
		uid := r.URL.Query().Get("user")
		role := r.URL.Query().Get("role")
		prRole := extsdk.RoleViewer
		if role == "editor" || role == "admin" {
			prRole = extsdk.RoleMember
		}
		return extsdk.Principal{UserID: uid, Role: prRole, SpaceSlug: "eng"}, nil
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ext/routes/ext-doc/collab/ws"
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	dial := func(room, clientID, user, role string) *websocket.Conn {
		t.Helper()
		u := fmt.Sprintf("%s?room=%s&client_id=%s&user=%s&role=%s", wsURL, room, clientID, user, role)
		c, _, dialErr := websocket.Dial(ctx, u, nil)
		if dialErr != nil {
			t.Fatalf("dial %s: %v", u, dialErr)
		}
		c.SetReadLimit(MaxCollabFrameBytes + 4096)
		return c
	}

	const room = "doc_ws_live"
	alice := dial(room, "cli_alice", "usr_alice", "editor")
	defer alice.CloseNow()
	waitRoomCondition(t, p.CollabHub(), room, "cli_alice joined as leader", 3*time.Second, func(st CollabRoomStatus) bool {
		return st.LeaderID == "cli_alice" && roomHasMember(st, "cli_alice")
	})

	bob := dial(room, "cli_bob", "usr_bob", "editor")
	defer bob.CloseNow()
	waitRoomCondition(t, p.CollabHub(), room, "cli_bob joined", 3*time.Second, func(st CollabRoomStatus) bool {
		return roomHasMember(st, "cli_bob")
	})

	// Joining bob triggers an EmptySyncStep1Frame to alice (Leader).
	_, triggerFrame, err := alice.Read(ctx)
	if err != nil {
		t.Fatalf("alice read leader Sync Step 1 trigger: %v", err)
	}
	if !bytes.Equal(triggerFrame, EmptySyncStep1Frame()) {
		t.Fatalf("expected Leader Sync Step 1 trigger %v, got %v", EmptySyncStep1Frame(), triggerFrame)
	}

	// Connect viewer Eve.
	eve := dial(room, "cli_eve", "usr_eve", "viewer")
	defer eve.CloseNow()
	waitRoomCondition(t, p.CollabHub(), room, "cli_eve joined", 3*time.Second, func(st CollabRoomStatus) bool {
		return roomHasMember(st, "cli_eve")
	})
	// Drain second leader Sync Step 1 trigger sent to alice when eve joined.
	_, triggerEve, err := alice.Read(ctx)
	if err != nil || !bytes.Equal(triggerEve, EmptySyncStep1Frame()) {
		t.Fatalf("alice read eve join trigger: got %v err=%v", triggerEve, err)
	}

	// 1. Alice sends opaque Sync Update -> both Bob and Eve receive exact bytes untouched.
	opaqueUpdate := makeSyncFrame(YSyncUpdate, []byte{0x01, 0x02, 0xfe, 0xff, 'Y', 'J', 'S'})
	if err := alice.Write(ctx, websocket.MessageBinary, opaqueUpdate); err != nil {
		t.Fatalf("alice write sync update: %v", err)
	}
	_, bobGot, err := bob.Read(ctx)
	if err != nil || !bytes.Equal(bobGot, opaqueUpdate) {
		t.Fatalf("bob expected exact opaqueUpdate, got %v err=%v", bobGot, err)
	}
	_, eveGot, err := eve.Read(ctx)
	if err != nil || !bytes.Equal(eveGot, opaqueUpdate) {
		t.Fatalf("eve expected exact opaqueUpdate, got %v err=%v", eveGot, err)
	}

	// 2. Viewer Eve sends Awareness -> allowed and delivered to Alice and Bob.
	eveAware := makeAwarenessFrame([]byte(`{"viewer":"eve","cursor":12}`))
	if err := eve.Write(ctx, websocket.MessageBinary, eveAware); err != nil {
		t.Fatalf("eve write awareness: %v", err)
	}
	_, aliceAw, err := alice.Read(ctx)
	if err != nil || !bytes.Equal(aliceAw, eveAware) {
		t.Fatalf("alice expected eve awareness, got %v err=%v", aliceAw, err)
	}
	_, bobAw, err := bob.Read(ctx)
	if err != nil || !bytes.Equal(bobAw, eveAware) {
		t.Fatalf("bob expected eve awareness, got %v err=%v", bobAw, err)
	}

	// 3. Viewer Eve attempts illegal Sync Update ([0, 2, ...]) -> MUST be rejected & reported via Auth frame.
	illegalWrite := makeSyncFrame(YSyncUpdate, []byte("malicious-viewer-write"))
	if err := eve.Write(ctx, websocket.MessageBinary, illegalWrite); err != nil {
		t.Fatalf("eve write illegal frame: %v", err)
	}
	_, authFrame, err := eve.Read(ctx)
	if err != nil {
		t.Fatalf("eve expected y-protocols Auth permission-denied frame, got err=%v", err)
	}
	parsedAuth, parseErr := ParseYProtocolFrame(authFrame)
	if parseErr != nil || parsedAuth.MsgType != YMsgAuth {
		t.Fatalf("expected YMsgAuth (2) frame for rejected viewer write, got %+v raw=%v", parsedAuth, authFrame)
	}
	if deniedCount.Load() < 1 {
		t.Fatalf("expected OnPermissionDenied callback to fire")
	}

	// Ensure Alice did NOT receive the illegal viewer write frame:
	// Bob sends a sentinel Awareness frame; Alice must receive Bob's sentinel as the very next frame (zero leaked writes).
	probeAware := makeAwarenessFrame([]byte(`{"probe":"after-illegal-write"}`))
	if err := bob.Write(ctx, websocket.MessageBinary, probeAware); err != nil {
		t.Fatalf("bob write probe awareness: %v", err)
	}
	_, nextForAlice, nextErr := alice.Read(ctx)
	if nextErr != nil {
		t.Fatalf("alice read sentinel awareness failed: %v", nextErr)
	}
	if !bytes.Equal(nextForAlice, probeAware) {
		t.Fatalf("security violation: unexpected frame received by editor before sentinel (possible viewer write leak): %v", nextForAlice)
	}

	// 4. Millisecond dynamic RevokeMember kicks Alice (Leader) immediately and promotes Bob!
	startRevoke := time.Now()
	kicked := p.CollabHub().RevokeMember(room, "usr_alice")
	if kicked != 1 {
		t.Fatalf("expected 1 kicked session for usr_alice, got %d", kicked)
	}
	_, _, aliceErr := alice.Read(ctx)
	elapsed := time.Since(startRevoke)
	if aliceErr == nil {
		t.Fatalf("expected alice WS connection to close immediately after RevokeMember")
	}
	if status := websocket.CloseStatus(aliceErr); status != WSClosePolicyRevoked {
		t.Fatalf("expected WS close status %d (4403), got %d (err=%v)", WSClosePolicyRevoked, status, aliceErr)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("expected prompt revocation disconnect, took %v", elapsed)
	}

	// Verify Leader rotated immediately from Alice to Bob.
	st := p.CollabHub().RoomStatus(room)
	if st.LeaderID != "cli_bob" || st.LeaderUserID != "usr_bob" {
		t.Fatalf("expected Leader to rotate to cli_bob, got leader_id=%q leader_user=%q", st.LeaderID, st.LeaderUserID)
	}

	// 5. Oversized frame (> 2 MiB) sent by bigClient -> server rejects and closes with StatusMessageTooBig.
	bigClient := dial(room, "cli_big", "usr_big", "editor")
	defer bigClient.CloseNow()
	waitRoomCondition(t, p.CollabHub(), room, "cli_big joined", 3*time.Second, func(st CollabRoomStatus) bool {
		return roomHasMember(st, "cli_big")
	})
	huge := make([]byte, MaxCollabFrameBytes+128)
	huge[0] = byte(YMsgSync)
	huge[1] = byte(YSyncUpdate)
	_ = bigClient.Write(ctx, websocket.MessageBinary, huge)
	// Drain any initial join-replay frames until the server's StatusMessageTooBig close arrives.
	var bigErr error
	for i := 0; i < 8; i++ {
		_, _, bigErr = bigClient.Read(ctx)
		if bigErr != nil {
			break
		}
	}
	if bigErr == nil {
		t.Fatalf("expected oversized >2MiB WS frame to be rejected and closed")
	}
	if st := websocket.CloseStatus(bigErr); st != websocket.StatusMessageTooBig {
		t.Fatalf("expected WS StatusMessageTooBig (%d), got %d (err=%v)", websocket.StatusMessageTooBig, st, bigErr)
	}

	// 6. Periodic RevokeChecker disconnects Bob automatically with 4403.
	revokedBob.Store(true)
	bobDeadlineCtx, bobCancel := context.WithTimeout(ctx, 2*time.Second)
	defer bobCancel()
	var bobRevokeErr error
	for i := 0; i < 8; i++ {
		_, _, bobRevokeErr = bob.Read(bobDeadlineCtx)
		if bobRevokeErr != nil {
			break
		}
	}
	if bobRevokeErr == nil {
		t.Fatalf("expected periodic RevokeChecker to kick usr_bob")
	}
	if st := websocket.CloseStatus(bobRevokeErr); st != WSClosePolicyRevoked {
		t.Fatalf("expected periodic revoke WS close status %d (4403), got %d (err=%v)", WSClosePolicyRevoked, st, bobRevokeErr)
	}
}

func TestCollabHub_HotLeaderSwitchMaterializeAndAutoColdEviction(t *testing.T) {
	flushCh := make(chan CollabFlushEvent, 16)
	p, err := NewPlugin(PluginConfig{
		CollabIdleTimeout: 120 * time.Millisecond,
		CollabFlushCallback: func(_ context.Context, ev CollabFlushEvent) {
			flushCh <- ev
		},
	})
	if err != nil {
		t.Fatalf("NewPlugin failed: %v", err)
	}
	defer func() { _ = p.Close() }()

	admin := extsdk.Principal{UserID: "usr_alice", Role: extsdk.RoleAdmin, SpaceSlug: "eng"}
	bobPr := extsdk.Principal{UserID: "usr_bob", Role: extsdk.RoleMember, SpaceSlug: "eng"}
	viewer := extsdk.Principal{UserID: "usr_viewer", Role: extsdk.RoleViewer, SpaceSlug: "eng"}

	const roomID = "doc_lifecycle"
	// Seed document in plugin store.
	createRes := invokeDocHTTP(t, p, admin, http.MethodPost, "/api/v1/ext/routes/ext-doc/docs", "", map[string]any{
		"doc_id":   roomID,
		"markdown": "# Lifecycle Doc <!-- #blk_h1 -->\n\nInitial paragraph. <!-- #blk_p1 -->\n",
	})
	if createRes.StatusCode != http.StatusCreated {
		t.Fatalf("seed doc failed: %d %s", createRes.StatusCode, string(createRes.Body))
	}

	// 1. Initially COLD.
	stRes := invokeDocHTTP(t, p, viewer, http.MethodGet, "/api/v1/ext/routes/ext-doc/collab/status", "room="+roomID, nil)
	if stRes.StatusCode != http.StatusOK || !strings.Contains(string(stRes.Body), `"state":"COLD"`) {
		t.Fatalf("expected COLD status initially, got %d %s", stRes.StatusCode, string(stRes.Body))
	}

	// 2. Editor A joins -> HOT, Leader = cli_a.
	sessA, stA, err := p.CollabHub().Join(context.Background(), JoinParams{
		RoomID:      roomID,
		DocID:       roomID,
		ClientID:    "cli_a",
		UserID:      "usr_alice",
		DisplayName: "Alice",
		Role:        CollabRoleEditor,
	})
	if err != nil || stA.State != CollabStateHot || stA.LeaderID != "cli_a" {
		t.Fatalf("expected HOT with Leader cli_a, got %+v err=%v", stA, err)
	}

	// 3. Editor A pushes 2 Sync Updates.
	u1 := makeSyncFrame(YSyncUpdate, []byte("delta-1"))
	u2 := makeSyncFrame(YSyncUpdate, []byte("delta-2"))
	if _, _, err := p.CollabHub().ProcessFrame(roomID, "cli_a", u1); err != nil {
		t.Fatalf("process u1: %v", err)
	}
	if _, _, err := p.CollabHub().ProcessFrame(roomID, "cli_a", u2); err != nil {
		t.Fatalf("process u2: %v", err)
	}

	// 4. Editor B joins -> receives u1 & u2 replayed; Editor A receives EmptySyncStep1Frame trigger.
	sessB, stB, err := p.CollabHub().Join(context.Background(), JoinParams{
		RoomID:      roomID,
		DocID:       roomID,
		ClientID:    "cli_b",
		UserID:      "usr_bob",
		DisplayName: "Bob",
		Role:        CollabRoleEditor,
	})
	if err != nil || stB.MemberCount != 2 || stB.LeaderID != "cli_a" {
		t.Fatalf("unexpected join B status: %+v err=%v", stB, err)
	}
	replayedB := sessB.DrainOutbound(10)
	if len(replayedB) != 2 || !bytes.Equal(replayedB[0], u1) || !bytes.Equal(replayedB[1], u2) {
		t.Fatalf("expected joiner B to receive [u1, u2] replay, got %d frames", len(replayedB))
	}
	leaderPrompt := sessA.DrainOutbound(10)
	if len(leaderPrompt) != 1 || !bytes.Equal(leaderPrompt[0], EmptySyncStep1Frame()) {
		t.Fatalf("expected Leader A to receive EmptySyncStep1Frame trigger, got %v", leaderPrompt)
	}

	// 5. Editor A leaves -> Leader switches to Editor B.
	p.CollabHub().Leave(roomID, "cli_a")
	stAfterLeave := p.CollabHub().RoomStatus(roomID)
	if stAfterLeave.LeaderID != "cli_b" || stAfterLeave.LeaderUserID != "usr_bob" {
		t.Fatalf("expected Leader rotation to cli_b, got %+v", stAfterLeave)
	}

	// 6. Materialize RBAC & optimistic locking & Leader guard:
	// 6a. Viewer forbidden
	vwMat := invokeDocHTTP(t, p, viewer, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/materialize", "", map[string]any{
		"room_id":  roomID,
		"markdown": "# Viewer Hack\n",
	})
	if vwMat.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer materialize, got %d", vwMat.StatusCode)
	}

	// 6b. Non-leader rejected with 409 NOT_LEADER
	nonLeaderMat := invokeDocHTTP(t, p, admin, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/rooms/"+roomID+"/materialize", "", map[string]any{
		"client_id":      "cli_a",
		"require_leader": true,
		"markdown":       "# Stale Leader\n",
	})
	if nonLeaderMat.StatusCode != http.StatusConflict || !strings.Contains(string(nonLeaderMat.Body), "NOT_LEADER") {
		t.Fatalf("expected 409 NOT_LEADER, got %d %s", nonLeaderMat.StatusCode, string(nonLeaderMat.Body))
	}

	// 6c. Stale base_version rejected with 409 VERSION_CONFLICT
	staleMat := invokeDocHTTP(t, p, bobPr, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/rooms/"+roomID+"/materialize", "", map[string]any{
		"client_id":    "cli_b",
		"base_version": 99,
		"markdown":     "# Stale Version\n",
	})
	if staleMat.StatusCode != http.StatusConflict || !strings.Contains(string(staleMat.Body), "VERSION_CONFLICT") {
		t.Fatalf("expected 409 VERSION_CONFLICT, got %d %s", staleMat.StatusCode, string(staleMat.Body))
	}

	// 6d. Valid Leader materialize succeeds, bumps doc version to 2, clears dirty & buffer!
	okMat := invokeDocHTTP(t, p, bobPr, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/rooms/"+roomID+"/materialize", "", map[string]any{
		"client_id":      "cli_b",
		"require_leader": true,
		"base_version":   1,
		"markdown":       "# Lifecycle Doc <!-- #blk_h1 -->\n\nMaterialized from HOT CRDT! <!-- #blk_p1 -->\n",
	})
	if okMat.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 materialize, got %d %s", okMat.StatusCode, string(okMat.Body))
	}
	savedDoc, ok := p.getDoc(roomID)
	if !ok || savedDoc.Version != 2 {
		t.Fatalf("expected persisted doc v2 after materialize, got ok=%v doc=%+v", ok, savedDoc)
	}
	stMat := p.CollabHub().RoomStatus(roomID)
	if stMat.Dirty || stMat.BufferedUpdates != 0 || stMat.LastMaterializedVer != 2 {
		t.Fatalf("expected clean room status after materialize, got %+v", stMat)
	}

	// 7. Rejoin-before-timeout cancels idle eviction cleanly.
	p.CollabHub().Leave(roomID, "cli_b")
	_, stRejoin, err := p.CollabHub().Join(context.Background(), JoinParams{
		RoomID:   roomID,
		ClientID: "cli_c",
		UserID:   "usr_bob",
		Role:     CollabRoleEditor,
	})
	if err != nil || stRejoin.State != CollabStateHot {
		t.Fatalf("expected HOT after quick rejoin, got %+v err=%v", stRejoin, err)
	}
	// Wait past the original 120ms idle timeout and confirm no stale timer evicted the active room.
	time.Sleep(160 * time.Millisecond)
	if p.CollabHub().ActiveRoomCount() != 1 {
		t.Fatalf("stale idle timer evicted active room prematurely")
	}

	// 8. Final member leaves -> idle timeout expires -> auto-COLD & memory released!
	p.CollabHub().Leave(roomID, "cli_c")
	var sawMat, sawEvict bool
	flushDeadline := time.After(2 * time.Second)
	for !(sawMat && sawEvict) {
		select {
		case ev := <-flushCh:
			if ev.RoomID == roomID && ev.Reason == "materialize" {
				sawMat = true
			}
			if ev.RoomID == roomID && ev.Reason == "idle_evict" && ev.NextState == CollabStateCold {
				sawEvict = true
			}
		case <-flushDeadline:
			t.Fatalf("timed out waiting for materialize & idle_evict FlushCallback events (sawMat=%v sawEvict=%v)", sawMat, sawEvict)
		}
	}
	if p.CollabHub().ActiveRoomCount() != 0 {
		t.Fatalf("expected room to evict to COLD and release memory, active=%d", p.CollabHub().ActiveRoomCount())
	}
	stCold := p.CollabHub().RoomStatus(roomID)
	if stCold.State != CollabStateCold || stCold.MemberCount != 0 {
		t.Fatalf("expected COLD status after idle eviction, got %+v", stCold)
	}
}

func TestCollabHTTP_FrameRelayEndpointsAndSecurity(t *testing.T) {
	p := newTestDocPlugin(t)
	editor := extsdk.Principal{UserID: "usr_ed", Role: extsdk.RoleMember, SpaceSlug: "eng"}
	viewer := extsdk.Principal{UserID: "usr_vw", Role: extsdk.RoleViewer, SpaceSlug: "eng"}
	const room = "room_http_relay"

	// 1. Editor joins via HTTP /collab/frame
	joinEd := invokeDocHTTP(t, p, editor, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/frame", "", map[string]any{
		"room_id":      room,
		"client_id":    "http_ed",
		"display_name": "Ed",
		"action":       "join",
	})
	if joinEd.StatusCode != http.StatusOK {
		t.Fatalf("editor HTTP join failed: %d %s", joinEd.StatusCode, string(joinEd.Body))
	}

	// 2. Viewer joins via HTTP /collab/frame
	joinVw := invokeDocHTTP(t, p, viewer, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/frame", "", map[string]any{
		"room_id":      room,
		"client_id":    "http_vw",
		"display_name": "Vw",
		"action":       "join",
	})
	if joinVw.StatusCode != http.StatusOK {
		t.Fatalf("viewer HTTP join failed: %d %s", joinVw.StatusCode, string(joinVw.Body))
	}

	// 3. Editor sends Sync Update via JSON base64
	syncFrame := makeSyncFrame(YSyncUpdate, []byte("http-relay-payload"))
	sendEd := invokeDocHTTP(t, p, editor, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/frame", "", map[string]any{
		"room_id":      room,
		"client_id":    "http_ed",
		"action":       "frame",
		"frame_base64": base64.StdEncoding.EncodeToString(syncFrame),
	})
	if sendEd.StatusCode != http.StatusOK {
		t.Fatalf("editor HTTP frame failed: %d %s", sendEd.StatusCode, string(sendEd.Body))
	}

	// 4. Viewer polls and receives the exact Sync Update frame
	pollVw := invokeDocHTTP(t, p, viewer, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/frame", "", map[string]any{
		"room_id":   room,
		"client_id": "http_vw",
		"action":    "poll",
	})
	if pollVw.StatusCode != http.StatusOK {
		t.Fatalf("viewer poll failed: %d %s", pollVw.StatusCode, string(pollVw.Body))
	}
	var pollBody struct {
		FramesBase64 []string `json:"frames_base64"`
	}
	if err := json.Unmarshal(pollVw.Body, &pollBody); err != nil || len(pollBody.FramesBase64) == 0 {
		t.Fatalf("expected polled frames, got %s", string(pollVw.Body))
	}
	gotBytes, _ := base64.StdEncoding.DecodeString(pollBody.FramesBase64[0])
	if !bytes.Equal(gotBytes, syncFrame) {
		t.Fatalf("polled frame mismatch: got %v want %v", gotBytes, syncFrame)
	}

	// 5. Viewer attempts Sync Update write over HTTP -> 403 VIEWER_WRITE_FORBIDDEN
	vwWrite := invokeDocHTTP(t, p, viewer, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/frame", "", map[string]any{
		"room_id":      room,
		"client_id":    "http_vw",
		"action":       "frame",
		"frame_base64": base64.StdEncoding.EncodeToString(makeSyncFrame(YSyncUpdate, []byte("forbidden"))),
	})
	if vwWrite.StatusCode != http.StatusForbidden || !strings.Contains(string(vwWrite.Body), "VIEWER_WRITE_FORBIDDEN") {
		t.Fatalf("expected 403 VIEWER_WRITE_FORBIDDEN, got %d %s", vwWrite.StatusCode, string(vwWrite.Body))
	}

	// 6. Oversized > 2 MiB frame over HTTP -> 413 FRAME_TOO_LARGE
	oversized := make([]byte, MaxCollabFrameBytes+10)
	oversized[0] = byte(YMsgSync)
	oversized[1] = byte(YSyncUpdate)
	bigRes := invokeDocHTTP(t, p, editor, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/frame", "", map[string]any{
		"room_id":      room,
		"client_id":    "http_ed",
		"action":       "frame",
		"frame_base64": base64.StdEncoding.EncodeToString(oversized),
	})
	if bigRes.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >2MiB HTTP frame, got %d %s", bigRes.StatusCode, string(bigRes.Body))
	}

	// 7. Raw application/octet-stream relay works for host wire bridges
	rawParams, _ := json.Marshal(wireclient.HTTPInvokeParams{
		Principal: editor,
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-doc/collab/frame",
		Query:     "room=" + room + "&client_id=http_ed",
		Headers:   map[string]string{"Content-Type": "application/octet-stream"},
		Body:      json.RawMessage(makeAwarenessFrame([]byte(`{"raw":true}`))),
	})
	// Direct handleWireHTTP test for raw binary payload (outside JSON RawMessage quoting)
	rawRes, err := p.handleWireHTTP(context.Background(), wireclient.HTTPInvokeParams{
		Principal: editor,
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-doc/collab/frame",
		Query:     "room=" + room + "&client_id=http_ed",
		Headers:   map[string]string{"Content-Type": "application/octet-stream"},
		Body:      makeAwarenessFrame([]byte(`{"raw":true}`)),
	})
	_ = rawParams
	if err != nil || rawRes.StatusCode != http.StatusOK {
		t.Fatalf("raw octet-stream frame relay failed: err=%v res=%d %s", err, rawRes.StatusCode, string(rawRes.Body))
	}

	// 8. GET /collab/ws over non-upgrade Wire HTTP returns 426 Upgrade Required with fallback pointers
	wsFallback := invokeDocHTTP(t, p, editor, http.MethodGet, "/api/v1/ext/routes/ext-doc/collab/ws", "room="+room, nil)
	if wsFallback.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("expected 426 Upgrade Required on non-WS wire call, got %d", wsFallback.StatusCode)
	}

	// 9. Revoke endpoint: viewer forbidden, editor succeeds
	vwRev := invokeDocHTTP(t, p, viewer, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/revoke", "", map[string]any{
		"room_id": room,
		"user_id": "usr_ed",
	})
	if vwRev.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer revoke, got %d", vwRev.StatusCode)
	}
	edRev := invokeDocHTTP(t, p, editor, http.MethodPost, "/api/v1/ext/routes/ext-doc/collab/revoke", "", map[string]any{
		"room_id": room,
		"user_id": "usr_vw",
	})
	if edRev.StatusCode != http.StatusOK || !strings.Contains(string(edRev.Body), `"revoked_sessions":1`) {
		t.Fatalf("expected 200 revoked_sessions=1, got %d %s", edRev.StatusCode, string(edRev.Body))
	}

	// 10. Host L2 CollabFrameRelayRequest contract (payload_base64 + X-FDBase-Collab-Role intersection)
	hostRelayRes, err := p.handleWireHTTP(context.Background(), wireclient.HTTPInvokeParams{
		Principal: editor,
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-doc/collab/frame",
		Headers: map[string]string{
			"X-FDBase-Collab-Room-ID":   room,
			"X-FDBase-Collab-Role":      "editor",
			"X-FDBase-Collab-User-ID":   "usr_host_ed",
			"X-FDBase-Collab-Ticket-ID": "tid_host_1",
		},
		Body: mustMarshalJSON(t, map[string]any{
			"room_id":        room,
			"plugin_id":      "ext-doc",
			"user_id":        "usr_host_ed",
			"role":           "editor",
			"message_type":   "binary",
			"payload_base64": base64.StdEncoding.EncodeToString(makeSyncFrame(YSyncUpdate, []byte("host-l2-relay"))),
		}),
	})
	if err != nil || hostRelayRes.StatusCode != http.StatusOK || !strings.Contains(string(hostRelayRes.Body), `"broadcast_frames"`) {
		t.Fatalf("host L2 CollabFrameRelayRequest failed: err=%v status=%d body=%s", err, hostRelayRes.StatusCode, string(hostRelayRes.Body))
	}

	// Host-scoped viewer ticket downgrades even an admin principal -> hard rejects Sync Update with 403 + reply_frames.
	downgradedRes, err := p.handleWireHTTP(context.Background(), wireclient.HTTPInvokeParams{
		Principal: editor,
		Method:    http.MethodPost,
		Path:      "/api/v1/ext/routes/ext-doc/collab/frame",
		Headers: map[string]string{
			"X-FDBase-Collab-Room-ID":   room,
			"X-FDBase-Collab-Role":      "viewer",
			"X-FDBase-Collab-User-ID":   "usr_host_vw",
			"X-FDBase-Collab-Ticket-ID": "tid_host_vw",
		},
		Body: mustMarshalJSON(t, map[string]any{
			"room_id":        room,
			"plugin_id":      "ext-doc",
			"user_id":        "usr_host_vw",
			"role":           "viewer",
			"message_type":   "binary",
			"payload_base64": base64.StdEncoding.EncodeToString(makeSyncFrame(YSyncUpdate, []byte("ticket-downgraded-write"))),
		}),
	})
	if err != nil || downgradedRes.StatusCode != http.StatusForbidden || !strings.Contains(string(downgradedRes.Body), `"reply_frames"`) {
		t.Fatalf("expected 403 + reply_frames for host-downgraded viewer ticket, got err=%v status=%d body=%s", err, downgradedRes.StatusCode, string(downgradedRes.Body))
	}
}

func TestCollabWS_HeaderIntersectionAntiEscalationAndTargetedRevoke(t *testing.T) {
	t.Run("StandaloneHandler_HeaderIntersectionAndTargetedRevoke", func(t *testing.T) {
		p := newTestDocPlugin(t)
		srv := httptest.NewServer(p.StandaloneHandler())
		defer srv.Close()

		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ext/routes/ext-doc/collab/ws"
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()

		const room = "room_ws_hdr_guard"
		waitRoomMembers := func(roomID string, want int) CollabRoomStatus {
			t.Helper()
			deadline := time.Now().Add(2 * time.Second)
			for {
				st := p.CollabHub().RoomStatus(roomID)
				if len(st.Members) >= want {
					return st
				}
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for %d members in room %s, got %+v", want, roomID, st.Members)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}

		// 1. Client A (editor, user-ed) connects via X-FDBase-Collab-* headers.
		clientA, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=cli_ed", wsBase, room), &websocket.DialOptions{
			HTTPHeader: http.Header{
				"X-FDBase-Collab-Room-ID":      []string{room},
				"X-FDBase-Collab-User-ID":      []string{"user-ed"},
				"X-FDBase-Collab-Role":         []string{"editor"},
				"X-FDBase-Collab-Display-Name": []string{"Alice Editor"},
			},
		})
		if err != nil {
			t.Fatalf("dial editor A: %v", err)
		}
		defer clientA.CloseNow()
		waitRoomMembers(room, 1)

		// 2. Client B (viewer, user-vw) connects to the same room via X-FDBase-Collab-* headers.
		clientB, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=cli_vw", wsBase, room), &websocket.DialOptions{
			HTTPHeader: http.Header{
				"X-FDBase-Collab-Room-ID":      []string{room},
				"X-FDBase-Collab-User-ID":      []string{"user-vw"},
				"X-FDBase-Collab-Role":         []string{"viewer"},
				"X-FDBase-Collab-Display-Name": []string{"Bob Viewer"},
			},
		})
		if err != nil {
			t.Fatalf("dial viewer B: %v", err)
		}
		defer clientB.CloseNow()

		// Drain leader Sync Step 1 trigger sent to A when B joined.
		_, trigger, err := clientA.Read(ctx)
		if err != nil || !bytes.Equal(trigger, EmptySyncStep1Frame()) {
			t.Fatalf("expected leader Sync Step 1 trigger on A, got %v err=%v", trigger, err)
		}

		// Verify /collab/status reflects exact bound user_id, display_name, and downgraded role.
		statusResp, err := http.Get(srv.URL + "/api/v1/ext/routes/ext-doc/collab/status?room=" + room)
		if err != nil {
			t.Fatalf("GET /collab/status: %v", err)
		}
		var st CollabRoomStatus
		if err := json.NewDecoder(statusResp.Body).Decode(&st); err != nil {
			statusResp.Body.Close()
			t.Fatalf("decode /collab/status: %v", err)
		}
		statusResp.Body.Close()
		if len(st.Members) != 2 {
			t.Fatalf("expected 2 members in room, got %+v", st.Members)
		}
		membersByID := map[string]CollabMemberInfo{}
		for _, m := range st.Members {
			membersByID[m.ClientID] = m
		}
		if ed := membersByID["cli_ed"]; ed.UserID != "user-ed" || ed.DisplayName != "Alice Editor" || ed.Role != CollabRoleEditor {
			t.Fatalf("unexpected editor A member info: %+v", ed)
		}
		if vw := membersByID["cli_vw"]; vw.UserID != "user-vw" || vw.DisplayName != "Bob Viewer" || vw.Role != CollabRoleViewer {
			t.Fatalf("unexpected viewer B member info: %+v", vw)
		}

		// 3. Viewer B sends Sync Update write frame -> hard-rejected with y-protocols/auth frame, A never receives it.
		illegalWrite := makeSyncFrame(YSyncUpdate, []byte{0x01, 0xba, 0xad, 0xf0, 0x0d})
		if err := clientB.Write(ctx, websocket.MessageBinary, illegalWrite); err != nil {
			t.Fatalf("viewer B write sync update: %v", err)
		}
		_, authFrame, err := clientB.Read(ctx)
		if err != nil {
			t.Fatalf("viewer B expected y-protocols/auth rejection frame, got err=%v", err)
		}
		parsedAuth, parseErr := ParseYProtocolFrame(authFrame)
		if parseErr != nil || parsedAuth.MsgType != YMsgAuth {
			t.Fatalf("expected YMsgAuth (2) rejection frame for viewer B, got %+v raw=%v", parsedAuth, authFrame)
		}

		// Sentinel Awareness frame from B must be the very next frame received by A (proving zero write leak).
		sentinel := makeAwarenessFrame([]byte(`{"sentinel":"after-viewer-write"}`))
		if err := clientB.Write(ctx, websocket.MessageBinary, sentinel); err != nil {
			t.Fatalf("viewer B write sentinel awareness: %v", err)
		}
		_, gotByA, err := clientA.Read(ctx)
		if err != nil {
			t.Fatalf("editor A read sentinel: %v", err)
		}
		if !bytes.Equal(gotByA, sentinel) {
			t.Fatalf("security violation: editor A received unexpected frame before sentinel (leaked viewer write?): %x", gotByA)
		}

		// 4. Cross-room hijack check: X-FDBase-Collab-Room-ID != query ?room must be rejected with HTTP 403.
		_, mismatchResp, mismatchErr := websocket.Dial(ctx, fmt.Sprintf("%s?room=other_room&client_id=cli_hijack", wsBase), &websocket.DialOptions{
			HTTPHeader: http.Header{
				"X-FDBase-Collab-Room-ID": []string{room},
				"X-FDBase-Collab-User-ID": []string{"user-hijack"},
				"X-FDBase-Collab-Role":    []string{"viewer"},
			},
		})
		if mismatchErr == nil || mismatchResp == nil || mismatchResp.StatusCode != http.StatusForbidden {
			statusCode := 0
			if mismatchResp != nil {
				statusCode = mismatchResp.StatusCode
			}
			t.Fatalf("expected 403 on cross-room header/query mismatch, got status=%d err=%v", statusCode, mismatchErr)
		}

		// 5. Standalone default (no headers) preserves standalone/editor convenience; ?role=viewer downgrades.
		const standaloneRoom = "room_standalone_compat"
		defConn, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=cli_def", wsBase, standaloneRoom), nil)
		if err != nil {
			t.Fatalf("dial standalone default: %v", err)
		}
		defer defConn.CloseNow()
		qVwConn, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=cli_qvw&role=viewer&user_id=user-qvw", wsBase, standaloneRoom), nil)
		if err != nil {
			t.Fatalf("dial standalone query viewer: %v", err)
		}
		defer qVwConn.CloseNow()
		stStandalone := waitRoomMembers(standaloneRoom, 2)
		standaloneMembers := map[string]CollabMemberInfo{}
		for _, m := range stStandalone.Members {
			standaloneMembers[m.ClientID] = m
		}
		if m := standaloneMembers["cli_def"]; m.UserID != "standalone" || m.Role != CollabRoleEditor {
			t.Fatalf("expected standalone default standalone/editor, got %+v", m)
		}
		if m := standaloneMembers["cli_qvw"]; m.UserID != "user-qvw" || m.Role != CollabRoleViewer {
			t.Fatalf("expected standalone ?role=viewer downgrade, got %+v", m)
		}

		// 6. Targeted POST /collab/revoke for user-vw kicks ONLY B (WS 4403), leaving A online.
		revokeBody := fmt.Sprintf(`{"room_id":%q,"user_id":"user-vw"}`, room)
		revResp, err := http.Post(srv.URL+"/api/v1/ext/routes/ext-doc/collab/revoke", "application/json", strings.NewReader(revokeBody))
		if err != nil {
			t.Fatalf("POST /collab/revoke: %v", err)
		}
		var revPayload struct {
			RevokedSessions int              `json:"revoked_sessions"`
			Status          CollabRoomStatus `json:"status"`
		}
		if err := json.NewDecoder(revResp.Body).Decode(&revPayload); err != nil {
			revResp.Body.Close()
			t.Fatalf("decode revoke response: %v", err)
		}
		revResp.Body.Close()
		if revResp.StatusCode != http.StatusOK || revPayload.RevokedSessions != 1 {
			t.Fatalf("expected 200 revoked_sessions=1, got status=%d payload=%+v", revResp.StatusCode, revPayload)
		}

		_, _, errB := clientB.Read(ctx)
		if errB == nil {
			t.Fatalf("expected viewer B to be disconnected after targeted revoke")
		}
		if code := websocket.CloseStatus(errB); code != WSClosePolicyRevoked {
			t.Fatalf("expected viewer B WS close code %d (4403), got %d (err=%v)", WSClosePolicyRevoked, code, errB)
		}

		// Verify editor A is still online and unaffected.
		stAfter := p.CollabHub().RoomStatus(room)
		if stAfter.MemberCount != 1 || len(stAfter.Members) != 1 || stAfter.Members[0].ClientID != "cli_ed" || stAfter.Members[0].UserID != "user-ed" {
			t.Fatalf("expected editor A to remain sole online member after revoking user-vw, got %+v", stAfter)
		}
		if err := clientA.Write(ctx, websocket.MessageBinary, makeSyncFrame(YSyncUpdate, []byte("editor-still-alive"))); err != nil {
			t.Fatalf("expected editor A connection to remain writable after revoking user-vw: %v", err)
		}
	})

	t.Run("HTTPHandlerWithPrincipal_ViewerPrincipalCannotEscalateViaHeader", func(t *testing.T) {
		p := newTestDocPlugin(t)
		srv := httptest.NewServer(p.HTTPHandlerWithPrincipal(func(r *http.Request) (extsdk.Principal, error) {
			if r.URL.Query().Get("client_id") == "cli_ed" {
				return extsdk.Principal{UserID: "usr_editor", Role: extsdk.RoleMember, SpaceSlug: "eng"}, nil
			}
			return extsdk.Principal{UserID: "usr_strict_viewer", Role: extsdk.RoleViewer, SpaceSlug: "eng"}, nil
		}))
		defer srv.Close()

		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ext/routes/ext-doc/collab/ws"
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()

		const room = "room_anti_escalate"

		editorConn, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=cli_ed", wsBase, room), nil)
		if err != nil {
			t.Fatalf("dial editor: %v", err)
		}
		defer editorConn.CloseNow()
		// Deterministic barrier: wait for cli_ed to finish ServeWS -> hub.Join and become Leader before dialing viewer.
		waitRoomCondition(t, p.CollabHub(), room, "cli_ed joined as leader", 3*time.Second, func(st CollabRoomStatus) bool {
			return st.LeaderID == "cli_ed" && roomHasMember(st, "cli_ed")
		})

		// Viewer Principal attempts to forge X-FDBase-Collab-Role: editor -> MUST stay locked as viewer!
		forgedConn, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=cli_forged", wsBase, room), &websocket.DialOptions{
			HTTPHeader: http.Header{
				"X-FDBase-Collab-Room-ID": []string{room},
				"X-FDBase-Collab-User-ID": []string{"usr_forged_viewer"},
				"X-FDBase-Collab-Role":    []string{"editor"},
			},
		})
		if err != nil {
			t.Fatalf("dial forged viewer: %v", err)
		}
		defer forgedConn.CloseNow()
		// Deterministic barrier: wait for cli_forged to finish ServeWS -> hub.Join.
		st := waitRoomCondition(t, p.CollabHub(), room, "cli_forged joined", 3*time.Second, func(s CollabRoomStatus) bool {
			return roomHasMember(s, "cli_forged")
		})

		// Drain leader Sync Step 1 trigger on editor.
		_, trigger, err := editorConn.Read(ctx)
		if err != nil || !bytes.Equal(trigger, EmptySyncStep1Frame()) {
			t.Fatalf("editor read join trigger: got %v err=%v", trigger, err)
		}

		// Verify forged viewer is strictly locked as viewer.
		var foundForged bool
		for _, m := range st.Members {
			if m.ClientID == "cli_forged" {
				foundForged = true
				if m.Role != CollabRoleViewer {
					t.Fatalf("security violation: viewer Principal escalated to %q via forged header", m.Role)
				}
			}
		}
		if !foundForged {
			t.Fatalf("cli_forged not found in room status: %+v", st.Members)
		}

		// Attempting Sync Update must be rejected with YMsgAuth and never reach editor.
		forgedWrite := makeSyncFrame(YSyncUpdate, []byte("escalated-write-attempt"))
		if err := forgedConn.Write(ctx, websocket.MessageBinary, forgedWrite); err != nil {
			t.Fatalf("forged viewer write: %v", err)
		}
		_, authFrame, err := forgedConn.Read(ctx)
		if err != nil {
			t.Fatalf("forged viewer expected YMsgAuth rejection frame: %v", err)
		}
		if parsed, pErr := ParseYProtocolFrame(authFrame); pErr != nil || parsed.MsgType != YMsgAuth {
			t.Fatalf("expected YMsgAuth rejection frame, got %+v err=%v", parsed, pErr)
		}

		sentinel := makeAwarenessFrame([]byte(`{"sentinel":"anti-escalation"}`))
		if err := forgedConn.Write(ctx, websocket.MessageBinary, sentinel); err != nil {
			t.Fatalf("forged viewer write sentinel: %v", err)
		}
		_, gotByEditor, err := editorConn.Read(ctx)
		if err != nil {
			t.Fatalf("editor read sentinel: %v", err)
		}
		if !bytes.Equal(gotByEditor, sentinel) {
			t.Fatalf("security violation: editor received leaked write from forged viewer: %x", gotByEditor)
		}
	})
}

func mustMarshalJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return b
}
