package main

import (
	"bytes"
	"context"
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
)

func newHANodeServer(t *testing.T, nodeID string, bus CollabClusterBus) (*Plugin, *httptest.Server, string) {
	t.Helper()
	p, err := NewPlugin(PluginConfig{
		CollabNodeID:      nodeID,
		CollabClusterBus:  bus,
		CollabIdleTimeout: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewPlugin(%s): %v", nodeID, err)
	}
	t.Cleanup(func() { _ = p.Close() })

	srv := httptest.NewServer(p.HTTPHandlerWithPrincipal(func(r *http.Request) (extsdk.Principal, error) {
		uid := r.URL.Query().Get("user")
		if uid == "" {
			uid = "usr_anon"
		}
		role := extsdk.RoleViewer
		if r.URL.Query().Get("role") == "editor" {
			role = extsdk.RoleMember
		}
		return extsdk.Principal{UserID: uid, Role: role, SpaceSlug: "eng"}, nil
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ext/routes/ext-doc/collab/ws"
	return p, srv, wsURL
}

func TestCollabHA_TwoNodesSyncViewerGuardAndCrossNodeRevoke(t *testing.T) {
	bus := NewInMemoryClusterBus()
	defer func() { _ = bus.Close() }()

	nodeA, _, wsA := newHANodeServer(t, "node-a", bus)
	nodeB, _, wsB := newHANodeServer(t, "node-b", bus)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const room = "room_ha_dual"

	// 1. Editor joins Node A; Viewer joins Node B on the same room.
	edConnA, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=cli_ed_a&user=usr_ed&role=editor", wsA, room), nil)
	if err != nil {
		t.Fatalf("dial editor on Node A: %v", err)
	}
	defer edConnA.CloseNow()
	waitRoomCondition(t, nodeA.CollabHub(), room, "editor joined on Node A", 3*time.Second, func(st CollabRoomStatus) bool {
		return st.LeaderID == "cli_ed_a" && roomHasMember(st, "cli_ed_a")
	})

	vwConnB, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=cli_vw_b&user=usr_vw&role=viewer", wsB, room), nil)
	if err != nil {
		t.Fatalf("dial viewer on Node B: %v", err)
	}
	defer vwConnB.CloseNow()
	waitRoomCondition(t, nodeB.CollabHub(), room, "viewer joined on Node B", 3*time.Second, func(st CollabRoomStatus) bool {
		return roomHasMember(st, "cli_vw_b")
	})

	// 2. Editor on Node A sends y-protocols Sync Update -> Node B's Viewer receives exact bytes in sub-second time.
	syncUpd := makeSyncFrame(YSyncUpdate, []byte{0x01, 0x02, 0x03, 'H', 'A', '-', 'S', 'Y', 'N', 'C'})
	t0 := time.Now()
	if err := edConnA.Write(ctx, websocket.MessageBinary, syncUpd); err != nil {
		t.Fatalf("Node A editor write sync update: %v", err)
	}
	_, gotSyncB, err := vwConnB.Read(ctx)
	if err != nil {
		t.Fatalf("Node B viewer read cross-node sync update: %v", err)
	}
	if !bytes.Equal(gotSyncB, syncUpd) {
		t.Fatalf("cross-node sync payload mismatch: got %x want %x", gotSyncB, syncUpd)
	}
	if elapsed := time.Since(t0); elapsed > 1*time.Second {
		t.Fatalf("expected sub-second cross-node sync, took %v", elapsed)
	}

	// 3. Editor on Node A sends Awareness -> Node B's Viewer receives exact bytes.
	awA := makeAwarenessFrame([]byte(`{"node":"node-a","user":"usr_ed","block_id":"blk_h1"}`))
	if err := edConnA.Write(ctx, websocket.MessageBinary, awA); err != nil {
		t.Fatalf("Node A editor write awareness: %v", err)
	}
	_, gotAwB, err := vwConnB.Read(ctx)
	if err != nil || !bytes.Equal(gotAwB, awA) {
		t.Fatalf("Node B viewer expected exact awareness frame, got %x err=%v", gotAwB, err)
	}

	// 4. Cross-node SyncStep1 -> SyncStep2 handshake: Viewer on B requests state -> Editor on A replies with Step2 -> Viewer on B receives it.
	step1 := EmptySyncStep1Frame()
	if err := vwConnB.Write(ctx, websocket.MessageBinary, step1); err != nil {
		t.Fatalf("Node B viewer write SyncStep1: %v", err)
	}
	_, gotStep1A, err := edConnA.Read(ctx)
	if err != nil || !bytes.Equal(gotStep1A, step1) {
		t.Fatalf("Node A editor expected cross-node SyncStep1, got %x err=%v", gotStep1A, err)
	}
	step2 := makeSyncFrame(YSyncStep2, []byte("full-crdt-state-v2"))
	if err := edConnA.Write(ctx, websocket.MessageBinary, step2); err != nil {
		t.Fatalf("Node A editor write SyncStep2: %v", err)
	}
	_, gotStep2B, err := vwConnB.Read(ctx)
	if err != nil || !bytes.Equal(gotStep2B, step2) {
		t.Fatalf("Node B viewer expected cross-node SyncStep2, got %x err=%v", gotStep2B, err)
	}

	// 5. Viewer on Node B attempts Sync Update write -> hard-rejected with YMsgAuth, zero write leaked to Node A!
	illegalWrite := makeSyncFrame(YSyncUpdate, []byte("illegal-viewer-write-node-b"))
	if err := vwConnB.Write(ctx, websocket.MessageBinary, illegalWrite); err != nil {
		t.Fatalf("Node B viewer write illegal sync update: %v", err)
	}
	_, authFrame, err := vwConnB.Read(ctx)
	if err != nil {
		t.Fatalf("Node B viewer expected YMsgAuth rejection frame: %v", err)
	}
	if pf, pErr := ParseYProtocolFrame(authFrame); pErr != nil || pf.MsgType != YMsgAuth {
		t.Fatalf("expected YMsgAuth (2), got %+v err=%v", pf, pErr)
	}

	// Viewer on Node B also cannot forge an internal YMsgClusterControl (127) revoke frame over WS!
	forgedCtrl := EncodeClusterRevokeFrame(room, "usr_ed", "forged-by-viewer")
	if err := vwConnB.Write(ctx, websocket.MessageBinary, forgedCtrl); err != nil {
		t.Fatalf("Node B viewer write forged control frame: %v", err)
	}

	// Sentinel Awareness from Node B Viewer MUST be the exact next frame received by Node A Editor (proving zero leaked write or forged control).
	sentinel := makeAwarenessFrame([]byte(`{"sentinel":"after-node-b-viewer-reject"}`))
	if err := vwConnB.Write(ctx, websocket.MessageBinary, sentinel); err != nil {
		t.Fatalf("Node B viewer write sentinel awareness: %v", err)
	}
	_, gotSentinelA, err := edConnA.Read(ctx)
	if err != nil {
		t.Fatalf("Node A editor read sentinel awareness: %v", err)
	}
	if !bytes.Equal(gotSentinelA, sentinel) {
		t.Fatalf("security violation: Node A editor received unexpected frame before sentinel: %x", gotSentinelA)
	}

	// 6. Calling RevokeMember on Node A automatically broadcasts over cluster bus and kicks Node B Viewer with WS 4403!
	startRevoke := time.Now()
	_ = nodeA.CollabHub().RevokeMember(room, "usr_vw")

	_, _, errB := vwConnB.Read(ctx)
	if errB == nil {
		t.Fatalf("expected Node B viewer to be disconnected after cross-node RevokeMember on Node A")
	}
	if code := websocket.CloseStatus(errB); code != WSClosePolicyRevoked {
		t.Fatalf("expected cross-node WS close code %d (4403), got %d (err=%v)", WSClosePolicyRevoked, code, errB)
	}
	if elapsed := time.Since(startRevoke); elapsed > 1*time.Second {
		t.Fatalf("expected fast cross-node revoke disconnect, took %v", elapsed)
	}

	// Node A's Editor remains online and unaffected.
	stA := nodeA.CollabHub().RoomStatus(room)
	if stA.MemberCount != 1 || stA.Members[0].ClientID != "cli_ed_a" {
		t.Fatalf("expected Node A editor to remain online, got %+v", stA)
	}
	if err := edConnA.Write(ctx, websocket.MessageBinary, makeSyncFrame(YSyncUpdate, []byte("still-alive"))); err != nil {
		t.Fatalf("expected Node A editor to stay writable: %v", err)
	}

	// 7. Global RevokeMember("", "usr_global") on Node A kicks sessions across multiple rooms on Node B with 4403.
	const roomGlobal = "room_ha_global_revoke"
	gConnB, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=cli_g_b&user=usr_global&role=viewer", wsB, roomGlobal), nil)
	if err != nil {
		t.Fatalf("dial global viewer on Node B: %v", err)
	}
	defer gConnB.CloseNow()
	waitRoomCondition(t, nodeB.CollabHub(), roomGlobal, "usr_global joined on Node B", 3*time.Second, func(st CollabRoomStatus) bool {
		return roomHasMember(st, "cli_g_b")
	})

	_ = nodeA.CollabHub().RevokeMember("", "usr_global")
	_, _, errG := gConnB.Read(ctx)
	if errG == nil || websocket.CloseStatus(errG) != WSClosePolicyRevoked {
		t.Fatalf("expected global cross-node revoke close 4403, got err=%v code=%d", errG, websocket.CloseStatus(errG))
	}
}

func TestCollabHA_ThreeNodeConcurrentStressNoLoopback(t *testing.T) {
	bus := NewInMemoryClusterBus()
	defer func() { _ = bus.Close() }()

	const (
		roomID       = "room_ha_stress"
		numNodes     = 3
		msgsPerNode  = 15
		sendBufDepth = 256
	)

	hubs := make([]*CollabHub, numNodes)
	sessions := make([]*CollabSession, numNodes)
	for i := 0; i < numNodes; i++ {
		hubs[i] = NewCollabHub(CollabHubConfig{
			NodeID:           fmt.Sprintf("node-%d", i),
			ClusterBus:       bus,
			MemberSendBuffer: sendBufDepth,
		})
		defer hubs[i].Close()

		sess, _, err := hubs[i].Join(context.Background(), JoinParams{
			RoomID:   roomID,
			ClientID: fmt.Sprintf("cli_n%d", i),
			UserID:   fmt.Sprintf("usr_n%d", i),
			Role:     CollabRoleEditor,
		})
		if err != nil {
			t.Fatalf("join node %d: %v", i, err)
		}
		sessions[i] = sess
	}

	var (
		receivedPerNode [numNodes]atomic.Int64
		stopReaders     = make(chan struct{})
		readersInit     sync.WaitGroup
		readersWG       sync.WaitGroup
	)
	for i := 0; i < numNodes; i++ {
		i := i
		readersInit.Add(1)
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			readersInit.Done()
			drain := func() {
				for {
					rem := sessions[i].DrainOutbound(256)
					if len(rem) == 0 {
						return
					}
					receivedPerNode[i].Add(int64(len(rem)))
				}
			}
			for {
				select {
				case <-stopReaders:
					drain()
					return
				case <-sessions[i].SendChan():
					receivedPerNode[i].Add(1)
				}
			}
		}()
	}
	readersInit.Wait()

	var writersWG sync.WaitGroup
	for i := 0; i < numNodes; i++ {
		i := i
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			for m := 0; m < msgsPerNode; m++ {
				upd := makeSyncFrame(YSyncUpdate, []byte(fmt.Sprintf("n%d-m%d", i, m)))
				if _, _, err := hubs[i].ProcessFrame(roomID, sessions[i].ClientID(), upd); err != nil {
					t.Errorf("node %d ProcessFrame failed: %v", i, err)
				}
			}
		}()
	}
	writersWG.Wait()
	close(stopReaders)
	readersWG.Wait()

	// Each node has 1 local editor and receives updates ONLY from the other (numNodes-1) nodes (strictly zero loopback).
	wantPerNode := int64((numNodes - 1) * msgsPerNode)
	for i := 0; i < numNodes; i++ {
		if got := receivedPerNode[i].Load(); got != wantPerNode {
			t.Fatalf("node %d expected %d remote frames (zero loopback), got %d", i, wantPerNode, got)
		}
	}
}

// fakePGNotifyBroker simulates PostgreSQL 17 LISTEN/NOTIFY across multiple nodes,
// strictly asserting the <= 7,500 B budget on every NOTIFY call (and echoing notifications
// back to ALL listeners including the sender, just like real PostgreSQL NOTIFY!).
type fakePGNotifyBroker struct {
	mu          sync.Mutex
	maxObserved int
	notifyCount int
	payloads    []string
	listeners   map[string]map[uint64]func(string)
	nextID      uint64
}

func newFakePGNotifyBroker() *fakePGNotifyBroker {
	return &fakePGNotifyBroker{
		listeners: make(map[string]map[uint64]func(string)),
	}
}

func (b *fakePGNotifyBroker) Notify(_ context.Context, channel, payload string) error {
	if len(payload) > MaxPGNotifyPayloadBytes {
		return fmt.Errorf("PG17 NOTIFY hard violation: payload %d > %d bytes", len(payload), MaxPGNotifyPayloadBytes)
	}
	b.mu.Lock()
	b.notifyCount++
	if len(payload) > b.maxObserved {
		b.maxObserved = len(payload)
	}
	b.payloads = append(b.payloads, payload)
	cbs := make([]func(string), 0, len(b.listeners[channel]))
	for _, fn := range b.listeners[channel] {
		cbs = append(cbs, fn)
	}
	b.mu.Unlock()

	// Deliver to ALL listeners (including origin node!) so anti-loopback filtering is genuinely exercised.
	for _, fn := range cbs {
		fn(payload)
	}
	return nil
}

func (b *fakePGNotifyBroker) Listen(_ context.Context, channel string, onPayload func(string)) (func() error, error) {
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	if b.listeners[channel] == nil {
		b.listeners[channel] = make(map[uint64]func(string))
	}
	b.listeners[channel][id] = onPayload
	b.mu.Unlock()

	return func() error {
		b.mu.Lock()
		if m := b.listeners[channel]; m != nil {
			delete(m, id)
		}
		b.mu.Unlock()
		return nil
	}, nil
}

func TestCollabHA_PGListenNotifyBus_8KBBoundaryOffloadLoopbackAndRevoke(t *testing.T) {
	broker := newFakePGNotifyBroker()
	snapStore := NewInMemoryAppDocSnapshotStore()

	busA, err := NewPGListenNotifyBus(context.Background(), PGListenNotifyBusConfig{
		Channel:       DefaultPGNotifyChannel,
		LocalNodeID:   "pg-node-a",
		Transport:     broker,
		SnapshotStore: snapStore,
	})
	if err != nil {
		t.Fatalf("NewPGListenNotifyBus A: %v", err)
	}
	defer func() { _ = busA.Close() }()

	busB, err := NewPGListenNotifyBus(context.Background(), PGListenNotifyBusConfig{
		Channel:       DefaultPGNotifyChannel,
		LocalNodeID:   "pg-node-b",
		Transport:     broker,
		SnapshotStore: snapStore,
	})
	if err != nil {
		t.Fatalf("NewPGListenNotifyBus B: %v", err)
	}
	defer func() { _ = busB.Close() }()

	// 1. Unit test: PG17 7,500 B boundary split + loopback filter + nil snapshot store error.
	var (
		gotOnA atomic.Int32
		gotOnB [][]byte
		muB    sync.Mutex
	)
	unsubA, err := busA.Subscribe("room_pg_unit", func(_, _ string, _ []byte) {
		gotOnA.Add(1)
	})
	if err != nil {
		t.Fatalf("subscribe A: %v", err)
	}
	defer unsubA()

	unsubB, err := busB.Subscribe("room_pg_unit", func(_, _ string, frame []byte) {
		muB.Lock()
		gotOnB = append(gotOnB, frame)
		muB.Unlock()
	})
	if err != nil {
		t.Fatalf("subscribe B: %v", err)
	}
	defer unsubB()

	// 1a. Inline frame (well below 7,500 B JSON after base64).
	smallFrame := makeSyncFrame(YSyncUpdate, bytes.Repeat([]byte("A"), 2048))
	if err := busA.Publish(context.Background(), "room_pg_unit", "pg-node-a", smallFrame); err != nil {
		t.Fatalf("publish small inline frame: %v", err)
	}

	// 1b. Boundary frame just over inline budget (~6,000 raw bytes -> ~8,000+ base64 JSON > 7,500 B) -> MUST offload to app_doc snapshot pointer!
	boundaryFrame := makeSyncFrame(YSyncUpdate, bytes.Repeat([]byte("B"), 5800))
	if err := busA.Publish(context.Background(), "room_pg_unit", "pg-node-a", boundaryFrame); err != nil {
		t.Fatalf("publish boundary offload frame: %v", err)
	}

	// 1c. Large 16 KiB frame -> MUST offload to app_doc snapshot pointer and reconstruct identically on Node B!
	largeFrame := makeSyncFrame(YSyncStep2, bytes.Repeat([]byte("L"), 16*1024))
	if err := busA.Publish(context.Background(), "room_pg_unit", "pg-node-a", largeFrame); err != nil {
		t.Fatalf("publish 16KiB snapshot frame: %v", err)
	}

	// Verify origin node A filtered EVERY own loopback notification (0 handler invocations on A).
	if gotOnA.Load() != 0 {
		t.Fatalf("loopback violation: origin node A received %d of its own notifications", gotOnA.Load())
	}
	statsA := busA.Stats()
	statsB := busB.Stats()
	if statsA.InlinePublished != 1 || statsA.SnapshotRefPublished != 2 || statsA.LoopbackFiltered != 3 {
		t.Fatalf("unexpected busA stats: %+v", statsA)
	}
	if statsB.SnapshotLoads != 2 {
		t.Fatalf("expected busB to load 2 app_doc snapshots, got %+v", statsB)
	}

	muB.Lock()
	if len(gotOnB) != 3 || !bytes.Equal(gotOnB[0], smallFrame) || !bytes.Equal(gotOnB[1], boundaryFrame) || !bytes.Equal(gotOnB[2], largeFrame) {
		t.Fatalf("busB received mismatched frames: count=%d", len(gotOnB))
	}
	muB.Unlock()

	// Verify EVERY PG NOTIFY payload strictly stayed <= 7,500 bytes and snapshot_ref envelopes contain app_doc:// pointer.
	broker.mu.Lock()
	if broker.maxObserved > MaxPGNotifyPayloadBytes {
		t.Fatalf("observed PG NOTIFY payload %d > %d", broker.maxObserved, MaxPGNotifyPayloadBytes)
	}
	var sawInline, sawSnapshotRef bool
	for _, p := range broker.payloads {
		var env PGNotifyEnvelope
		if err := json.Unmarshal([]byte(p), &env); err != nil {
			t.Fatalf("invalid PGNotifyEnvelope JSON: %v", err)
		}
		if env.OriginNodeID != "pg-node-a" {
			t.Fatalf("missing origin_node_id in envelope: %+v", env)
		}
		if env.Kind == "frame" {
			sawInline = true
		}
		if env.Kind == "snapshot_ref" && strings.HasPrefix(env.SnapshotRef, "app_doc://") {
			sawSnapshotRef = true
		}
	}
	broker.mu.Unlock()
	if !sawInline || !sawSnapshotRef {
		t.Fatalf("expected both inline and app_doc snapshot_ref PG NOTIFY payloads (inline=%v snap=%v)", sawInline, sawSnapshotRef)
	}

	// 1d. Oversized frame with nil snapshot store fails closed with ErrPGNotifyPayloadTooLarge without calling Notify!
	var notifyCalled atomic.Int32
	noSnapBus, err := NewPGListenNotifyBus(context.Background(), PGListenNotifyBusConfig{
		LocalNodeID: "pg-nosnap",
		Transport: &PGCallbackTransport{
			ExecNotify: func(_ context.Context, query, ch, payload string) error {
				if query != "SELECT pg_notify($1, $2)" {
					t.Errorf("unexpected SQL query: %q", query)
				}
				if len(payload) > MaxPGNotifyPayloadBytes {
					t.Errorf("oversized payload leaked to SQL: %d", len(payload))
				}
				notifyCalled.Add(1)
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewPGListenNotifyBus noSnap: %v", err)
	}
	defer func() { _ = noSnapBus.Close() }()

	if err := noSnapBus.Publish(context.Background(), "r1", "pg-nosnap", largeFrame); !errors.Is(err, ErrPGNotifyPayloadTooLarge) {
		t.Fatalf("expected ErrPGNotifyPayloadTooLarge when snapshot store is nil, got %v", err)
	}
	if notifyCalled.Load() != 0 {
		t.Fatalf("expected 0 SQL pg_notify calls for rejected oversized frame, got %d", notifyCalled.Load())
	}
	// Small frame succeeds through PGCallbackTransport SQL adapter.
	if err := noSnapBus.Publish(context.Background(), "r1", "pg-nosnap", smallFrame); err != nil {
		t.Fatalf("expected small frame via PGCallbackTransport to succeed: %v", err)
	}
	if notifyCalled.Load() != 1 {
		t.Fatalf("expected 1 SQL pg_notify call, got %d", notifyCalled.Load())
	}

	// 2. End-to-end 2-node CollabHub over PGListenNotifyBus: inline update + 16KiB snapshot update + cross-node 4403 revoke!
	nodeA, _, wsA := newHANodeServer(t, "pg-node-a", busA)
	nodeB, _, wsB := newHANodeServer(t, "pg-node-b", busB)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const pgRoom = "room_pg_e2e"

	edA, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=ed_pg&user=usr_ed&role=editor", wsA, pgRoom), nil)
	if err != nil {
		t.Fatalf("dial pg editor A: %v", err)
	}
	defer edA.CloseNow()
	waitRoomCondition(t, nodeA.CollabHub(), pgRoom, "ed_pg joined", 3*time.Second, func(st CollabRoomStatus) bool {
		return roomHasMember(st, "ed_pg")
	})

	vwB, _, err := websocket.Dial(ctx, fmt.Sprintf("%s?room=%s&client_id=vw_pg&user=usr_vw_pg&role=viewer", wsB, pgRoom), nil)
	if err != nil {
		t.Fatalf("dial pg viewer B: %v", err)
	}
	defer vwB.CloseNow()
	vwB.SetReadLimit(MaxCollabFrameBytes + 4096)
	waitRoomCondition(t, nodeB.CollabHub(), pgRoom, "vw_pg joined", 3*time.Second, func(st CollabRoomStatus) bool {
		return roomHasMember(st, "vw_pg")
	})

	// Send 16 KiB Sync Update from Node A -> offloads via app_doc snapshot pointer -> arrives intact on Node B WS!
	bigUpdate := makeSyncFrame(YSyncUpdate, bytes.Repeat([]byte("P"), 16*1024))
	if err := edA.Write(ctx, websocket.MessageBinary, bigUpdate); err != nil {
		t.Fatalf("pg editor A write 16KiB update: %v", err)
	}
	_, gotBigB, err := vwB.Read(ctx)
	if err != nil || !bytes.Equal(gotBigB, bigUpdate) {
		t.Fatalf("pg viewer B expected intact 16KiB update via app_doc pointer, got len=%d err=%v", len(gotBigB), err)
	}

	// Revoke usr_vw_pg on Node A -> PG NOTIFY kind="revoke" -> Node B disconnects viewer with WS 4403!
	_ = nodeA.CollabHub().RevokeMember(pgRoom, "usr_vw_pg")
	_, _, revErrB := vwB.Read(ctx)
	if revErrB == nil || websocket.CloseStatus(revErrB) != WSClosePolicyRevoked {
		t.Fatalf("expected PG cross-node revoke close 4403 on Node B, got err=%v code=%d", revErrB, websocket.CloseStatus(revErrB))
	}
	if busA.Stats().RevokesPublished < 1 {
		t.Fatalf("expected busA RevokesPublished >= 1, got %+v", busA.Stats())
	}
}
