// Package main implements the pure Go y-protocols binary frame transparent relay
// and Hot CRDT / Cold .fdbdoc.md room state machine for ext-doc V1 realtime collaboration.
//
// Design invariants:
//   - Zero CRDT AST / @lexical/yjs Y.XmlElement server-side reconstruction:
//     only the outer lib0 varuint message type (and Sync sub-type) is inspected;
//     payload bytes are relayed transparently and untouched.
//   - Strict defense-in-depth RBAC:
//     viewers may receive Sync/Awareness broadcasts and send Sync Step 1 / Awareness,
//     but are hard-rejected from sending Sync Update ([0, 2, ...]) or Sync Step 2 ([0, 1, ...]) write frames.
//   - Millisecond dynamic revocation via RevokeMember(roomID, userID) and periodic RevokeChecker.
//   - Bounded in-memory update buffers and automatic Hot -> Cold eviction after idle timeout.
//
// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd. and FDBase Contributors.
// Licensed under the Apache License, Version 2.0.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	// MaxCollabFrameBytes caps a single y-protocols binary frame at 2 MiB to prevent OOM DoS.
	MaxCollabFrameBytes = 2 * 1024 * 1024

	// DefaultCollabIdleTimeout is the default wait after the last member leaves before Cold eviction.
	DefaultCollabIdleTimeout = 30 * time.Second

	// DefaultMaxBufferedUpdates caps cached incremental Sync frames per Hot room.
	DefaultMaxBufferedUpdates = 256

	// DefaultMaxBufferedBytes caps total cached binary update bytes per Hot room.
	DefaultMaxBufferedBytes = 4 * 1024 * 1024

	// DefaultMemberSendBuffer is the per-member outbound binary frame channel capacity.
	DefaultMemberSendBuffer = 64

	// DefaultRevocationCheckInterval controls periodic ACL re-validation on live WS connections.
	DefaultRevocationCheckInterval = 2 * time.Second

	// WSClosePolicyRevoked is the custom WebSocket close code sent on dynamic permission revocation.
	WSClosePolicyRevoked websocket.StatusCode = 4403
)

// Standard y-protocols top-level message types (outer varuint).
const (
	YMsgSync           uint64 = 0
	YMsgAwareness      uint64 = 1
	YMsgAuth           uint64 = 2
	YMsgQueryAwareness uint64 = 3
)

// Standard y-protocols Sync sub-message types (second varuint when top-level == YMsgSync).
const (
	YSyncStep1  uint64 = 0
	YSyncStep2  uint64 = 1
	YSyncUpdate uint64 = 2
)

// CollabRole represents a room participant's effective collaboration role.
type CollabRole string

const (
	CollabRoleEditor CollabRole = "editor"
	CollabRoleViewer CollabRole = "viewer"
)

// CollabRoomState represents the Hot CRDT / Cold .fdbdoc.md room lifecycle state.
type CollabRoomState string

const (
	CollabStateCold CollabRoomState = "COLD"
	CollabStateHot  CollabRoomState = "HOT"
)

// Sentinel errors returned by the collaboration hub.
var (
	ErrFrameEmpty           = errors.New("collab frame is empty")
	ErrFrameTooLarge        = errors.New("collab frame exceeds 2 MiB maximum size")
	ErrFrameMalformed       = errors.New("malformed y-protocols varuint frame header")
	ErrViewerWriteForbidden = errors.New("viewer role is not permitted to send Sync Update write frames")
	ErrMemberNotFound       = errors.New("collab member not found in room")
	ErrMemberRevoked        = errors.New("collab member access has been revoked")
	ErrRoomNotFound         = errors.New("collab room not found")
	ErrInvalidRoomID        = errors.New("invalid collab room_id")
	ErrHubClosed            = errors.New("collab hub is closed")
)

// ParsedYFrame describes only the outer y-protocols varuint routing header.
// The payload itself is never decoded or modified.
type ParsedYFrame struct {
	MsgType    uint64
	HasSyncSub bool
	SyncSub    uint64
	HeaderLen  int
}

// IsWriteFrame returns true if this frame mutates document CRDT state (Sync Update or Sync Step 2).
func (f ParsedYFrame) IsWriteFrame() bool {
	return f.MsgType == YMsgSync && (f.SyncSub == YSyncUpdate || f.SyncSub == YSyncStep2)
}

// DecodeVarUint reads one unsigned lib0/y-protocols variable-length integer (max 5 bytes / uint32).
func DecodeVarUint(data []byte) (uint64, int, error) {
	if len(data) == 0 {
		return 0, 0, ErrFrameMalformed
	}
	var (
		val   uint64
		shift uint
	)
	for i := 0; i < len(data) && i < 5; i++ {
		b := data[i]
		val |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return val, i + 1, nil
		}
		shift += 7
	}
	return 0, 0, ErrFrameMalformed
}

// EncodeVarUint appends one unsigned lib0/y-protocols varuint to dst.
func EncodeVarUint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v&0x7f)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

// ParseYProtocolFrame inspects only the outer y-protocols varuint message type (and Sync subtype).
func ParseYProtocolFrame(frame []byte) (ParsedYFrame, error) {
	if len(frame) == 0 {
		return ParsedYFrame{}, ErrFrameEmpty
	}
	if len(frame) > MaxCollabFrameBytes {
		return ParsedYFrame{}, ErrFrameTooLarge
	}
	msgType, n1, err := DecodeVarUint(frame)
	if err != nil {
		return ParsedYFrame{}, err
	}
	out := ParsedYFrame{
		MsgType:   msgType,
		HeaderLen: n1,
	}
	if msgType == YMsgSync {
		sub, n2, err := DecodeVarUint(frame[n1:])
		if err != nil {
			return ParsedYFrame{}, err
		}
		out.HasSyncSub = true
		out.SyncSub = sub
		out.HeaderLen = n1 + n2
	}
	return out, nil
}

// BuildYProtocolFrame constructs a valid y-protocols binary frame from message type, optional sync subtype, and opaque payload.
func BuildYProtocolFrame(msgType uint64, syncSub *uint64, payload []byte) []byte {
	buf := make([]byte, 0, len(payload)+4)
	buf = EncodeVarUint(buf, msgType)
	if syncSub != nil {
		buf = EncodeVarUint(buf, *syncSub)
	}
	return append(buf, payload...)
}

// EmptySyncStep1Frame builds a standard y-protocols Sync Step 1 frame with an empty state vector ([0, 0, 1, 0])
// used to prompt the room Leader to reply with its full Sync Step 2 state for a new joiner.
func EmptySyncStep1Frame() []byte {
	return []byte{byte(YMsgSync), byte(YSyncStep1), 0x01, 0x00}
}

// EncodeYAuthPermissionDenied encodes a y-protocols/auth permission-denied frame ([2, 0, reasonLen, reason...]).
func EncodeYAuthPermissionDenied(reason string) []byte {
	if reason == "" {
		reason = ErrViewerWriteForbidden.Error()
	}
	raw := []byte(reason)
	buf := make([]byte, 0, len(raw)+6)
	buf = EncodeVarUint(buf, YMsgAuth)
	buf = EncodeVarUint(buf, 0) // MessagePermissionDenied = 0
	buf = EncodeVarUint(buf, uint64(len(raw)))
	return append(buf, raw...)
}

// CollabFlushEvent is passed to FlushCallback when a room materializes or auto-evicts to COLD.
type CollabFlushEvent struct {
	RoomID                string          `json:"room_id"`
	DocID                 string          `json:"doc_id"`
	Reason                string          `json:"reason"` // "materialize" | "idle_evict" | "hub_close"
	PreviousState         CollabRoomState `json:"previous_state"`
	NextState             CollabRoomState `json:"next_state"`
	BufferedUpdateCount   int             `json:"buffered_update_count"`
	BufferedBytes         int             `json:"buffered_bytes"`
	UpdateSeq             uint64          `json:"update_seq"`
	Dirty                 bool            `json:"dirty"`
	LastMaterializedVer   int             `json:"last_materialized_version"`
	LastMaterializedHash  string          `json:"last_materialized_hash,omitempty"`
	FlushedAt             time.Time       `json:"flushed_at"`
}

// CollabHubConfig configures the pure Go y-protocols collaboration hub.
type CollabHubConfig struct {
	NodeID                  string
	ClusterBus              CollabClusterBus
	IdleTimeout             time.Duration
	MaxFrameBytes           int
	MaxBufferedUpdates      int
	MaxBufferedBytes        int
	MemberSendBuffer        int
	RevocationCheckInterval time.Duration
	RevokeChecker           func(ctx context.Context, roomID, userID string) (allowed bool, role CollabRole)
	FlushCallback           func(ctx context.Context, ev CollabFlushEvent)
	OnPermissionDenied      func(roomID, clientID, userID string, frame ParsedYFrame)
}

// CollabMemberInfo is the public presence snapshot of a connected participant.
type CollabMemberInfo struct {
	ClientID    string     `json:"client_id"`
	UserID      string     `json:"user_id"`
	DisplayName string     `json:"display_name,omitempty"`
	Role        CollabRole `json:"role"`
	IsLeader    bool       `json:"is_leader"`
	Transport   string     `json:"transport"` // "ws" | "http" | "memory"
	JoinedAt    time.Time  `json:"joined_at"`
	LastSeenAt  time.Time  `json:"last_seen_at"`
}

// CollabRoomStatus is returned by GET /collab/status and materialization endpoints.
type CollabRoomStatus struct {
	RoomID                string             `json:"room_id"`
	DocID                 string             `json:"doc_id"`
	State                 CollabRoomState    `json:"state"`
	LeaderID              string             `json:"leader_id,omitempty"`
	LeaderUserID          string             `json:"leader_user_id,omitempty"`
	MemberCount           int                `json:"member_count"`
	Members               []CollabMemberInfo `json:"members"`
	BufferedUpdates       int                `json:"buffered_updates"`
	BufferedBytes         int                `json:"buffered_bytes"`
	UpdateSeq             uint64             `json:"update_seq"`
	RejectedWrites        uint64             `json:"rejected_writes"`
	Dirty                 bool               `json:"dirty"`
	LastMaterializedAt    string             `json:"last_materialized_at,omitempty"`
	LastMaterializedVer   int                `json:"last_materialized_version,omitempty"`
	LastMaterializedHash  string             `json:"last_materialized_hash,omitempty"`
	IdleTimeoutMS         int64              `json:"idle_timeout_ms"`
}

// CollabSession represents a joined client handle in a collaboration room.
type CollabSession struct {
	hub         *CollabHub
	roomID      string
	clientID    string
	userID      string
	displayName string
	transport   string
	joinedAt    time.Time

	mu             sync.Mutex
	role           CollabRole
	lastSeenAt     time.Time
	lastAwareness  []byte
	closed         bool
	revoked        bool
	revokeReason   string
	onClose        func(code websocket.StatusCode, reason string)
	sendCh         chan []byte
	doneCh         chan struct{}
}

// ClientID returns the unique client session identifier.
func (s *CollabSession) ClientID() string { return s.clientID }

// UserID returns the authenticated principal user ID.
func (s *CollabSession) UserID() string { return s.userID }

// RoomID returns the room ID this session belongs to.
func (s *CollabSession) RoomID() string { return s.roomID }

// Role returns the current collaboration role (editor or viewer).
func (s *CollabSession) Role() CollabRole {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.role
}

// SendChan returns the outbound binary frame channel for this session.
func (s *CollabSession) SendChan() <-chan []byte { return s.sendCh }

// Done is closed when the session is disconnected or revoked.
func (s *CollabSession) Done() <-chan struct{} { return s.doneCh }

// IsRevoked reports whether the session was terminated via RevokeMember or RevokeChecker.
func (s *CollabSession) IsRevoked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revoked
}

// DrainOutbound non-blockingly drains all currently queued outbound binary frames (used by HTTP frame relay).
func (s *CollabSession) DrainOutbound(limit int) [][]byte {
	if limit <= 0 {
		limit = 64
	}
	out := make([][]byte, 0, 8)
	for len(out) < limit {
		select {
		case f, ok := <-s.sendCh:
			if !ok {
				return out
			}
			out = append(out, f)
		default:
			return out
		}
	}
	return out
}

func (s *CollabSession) enqueue(frame []byte) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	ch := s.sendCh
	s.mu.Unlock()

	cp := make([]byte, len(frame))
	copy(cp, frame)
	select {
	case ch <- cp:
		return true
	default:
		// Drop oldest unread frame if slow consumer saturates its bounded buffer so broadcasters never stall.
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- cp:
			return true
		default:
			return false
		}
	}
}

func (s *CollabSession) terminate(revoked bool, code websocket.StatusCode, reason string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if revoked {
		s.revoked = true
		s.revokeReason = reason
	}
	cb := s.onClose
	close(s.doneCh)
	s.mu.Unlock()
	if cb != nil {
		cb(code, reason)
	}
}

type bufferedUpdate struct {
	seq   uint64
	frame []byte
}

type collabRoom struct {
	roomID   string
	docID    string
	state    CollabRoomState
	members  map[string]*CollabSession
	joinSeq  []string // ordered clientIDs for deterministic Leader election
	leaderID string

	updates       []bufferedUpdate
	bufferedBytes int
	updateSeq     uint64
	rejectedWrite uint64
	dirty         bool

	lastMaterializedAt   time.Time
	lastMaterializedVer  int
	lastMaterializedHash string

	idleTimer *time.Timer
	evictGen  uint64
}

// CollabHub coordinates Hot CRDT / Cold .fdbdoc.md collaboration rooms in pure Go.
type CollabHub struct {
	cfg    CollabHubConfig
	nodeID string
	mu     sync.RWMutex
	rooms  map[string]*collabRoom
	closed bool
	seqGen atomic.Uint64

	// subMu strictly precedes mu in lock hierarchy (never acquire subMu while holding mu).
	subMu      sync.Mutex
	subClosed  bool
	ctrlUnsub  func()
	roomUnsubs map[string]func()
}

// NewCollabHub creates a new collaboration hub with safe bounded defaults.
func NewCollabHub(cfg CollabHubConfig) *CollabHub {
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = DefaultCollabIdleTimeout
	}
	if cfg.MaxFrameBytes <= 0 || cfg.MaxFrameBytes > MaxCollabFrameBytes {
		cfg.MaxFrameBytes = MaxCollabFrameBytes
	}
	if cfg.MaxBufferedUpdates <= 0 {
		cfg.MaxBufferedUpdates = DefaultMaxBufferedUpdates
	}
	if cfg.MaxBufferedBytes <= 0 {
		cfg.MaxBufferedBytes = DefaultMaxBufferedBytes
	}
	if cfg.MemberSendBuffer <= 0 {
		cfg.MemberSendBuffer = DefaultMemberSendBuffer
	}
	if cfg.RevocationCheckInterval <= 0 {
		cfg.RevocationCheckInterval = DefaultRevocationCheckInterval
	}
	nodeID := strings.TrimSpace(cfg.NodeID)
	if nodeID == "" {
		nodeID = generateCollabNodeID()
	}
	h := &CollabHub{
		cfg:        cfg,
		nodeID:     nodeID,
		rooms:      make(map[string]*collabRoom),
		roomUnsubs: make(map[string]func()),
	}
	if cfg.ClusterBus != nil {
		if unsub, err := cfg.ClusterBus.Subscribe(CollabClusterControlRoom, h.handleClusterMessage); err == nil {
			h.ctrlUnsub = unsub
		}
	}
	return h
}

// NodeID returns this hub replica's unique cluster node identifier.
func (h *CollabHub) NodeID() string { return h.nodeID }

// Close shuts down all active rooms, cancels idle timers, and disconnects all members cleanly.
func (h *CollabHub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	var (
		sessions []*CollabSession
		events   []CollabFlushEvent
	)
	now := time.Now().UTC()
	for id, r := range h.rooms {
		if r.idleTimer != nil {
			r.idleTimer.Stop()
			r.idleTimer = nil
		}
		for _, m := range r.members {
			sessions = append(sessions, m)
		}
		events = append(events, CollabFlushEvent{
			RoomID:               r.roomID,
			DocID:                r.docID,
			Reason:               "hub_close",
			PreviousState:        r.state,
			NextState:            CollabStateCold,
			BufferedUpdateCount:  len(r.updates),
			BufferedBytes:        r.bufferedBytes,
			UpdateSeq:            r.updateSeq,
			Dirty:                r.dirty,
			LastMaterializedVer:  r.lastMaterializedVer,
			LastMaterializedHash: r.lastMaterializedHash,
			FlushedAt:            now,
		})
		delete(h.rooms, id)
	}
	flushCB := h.cfg.FlushCallback
	h.mu.Unlock()

	for _, s := range sessions {
		s.terminate(false, websocket.StatusGoingAway, "collab hub shutting down")
	}
	h.unsubscribeAllClusterRooms()
	if flushCB != nil {
		ctx := context.Background()
		for _, ev := range events {
			flushCB(ctx, ev)
		}
	}
}

// NormalizeRoomID validates and trims a room identifier.
func NormalizeRoomID(roomID string) (string, error) {
	id := strings.TrimSpace(roomID)
	if id == "" {
		id = "default"
	}
	if len(id) > 256 || strings.ContainsAny(id, "\x00\r\n\\") || strings.Contains(id, "..") {
		return "", ErrInvalidRoomID
	}
	return id, nil
}

// JoinParams describes a participant joining a room.
type JoinParams struct {
	RoomID      string
	DocID       string
	ClientID    string
	UserID      string
	DisplayName string
	Role        CollabRole
	Transport   string
	OnClose     func(code websocket.StatusCode, reason string)
}

// Join adds a member to a room, transitions COLD -> HOT, elects a Leader, replays cached state,
// and triggers Leader Sync Step 1 when a non-leader member joins.
func (h *CollabHub) Join(ctx context.Context, p JoinParams) (*CollabSession, CollabRoomStatus, error) {
	roomID, err := NormalizeRoomID(p.RoomID)
	if err != nil {
		return nil, CollabRoomStatus{}, err
	}
	userID := strings.TrimSpace(p.UserID)
	if userID == "" {
		userID = "anonymous"
	}
	role := normalizeCollabRole(p.Role)
	if h.cfg.RevokeChecker != nil {
		allowed, checkedRole := h.cfg.RevokeChecker(ctx, roomID, userID)
		if !allowed {
			return nil, CollabRoomStatus{}, ErrMemberRevoked
		}
		if checkedRole == CollabRoleEditor || checkedRole == CollabRoleViewer {
			role = checkedRole
		}
	}
	clientID := strings.TrimSpace(p.ClientID)
	if clientID == "" {
		clientID = fmt.Sprintf("cli_%d_%d", time.Now().UTC().UnixNano(), h.seqGen.Add(1))
	}
	docID := strings.TrimSpace(p.DocID)
	if docID == "" {
		docID = roomID
	}
	transport := strings.TrimSpace(p.Transport)
	if transport == "" {
		transport = "memory"
	}
	displayName := strings.TrimSpace(p.DisplayName)
	if displayName == "" {
		displayName = userID
	}

	now := time.Now().UTC()

	// Ensure cluster subscription is active before inserting room so no cross-node frame is missed.
	h.ensureClusterRoomSubscribed(roomID)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, CollabRoomStatus{}, ErrHubClosed
	}
	r, ok := h.rooms[roomID]
	if !ok {
		r = &collabRoom{
			roomID:  roomID,
			docID:   docID,
			state:   CollabStateHot,
			members: make(map[string]*CollabSession),
		}
		h.rooms[roomID] = r
	} else {
		// Cancel any pending Cold eviction timer and increment generation so stale callbacks are ignored.
		if r.idleTimer != nil {
			r.idleTimer.Stop()
			r.idleTimer = nil
		}
		r.evictGen++
		r.state = CollabStateHot
		if r.docID == "" {
			r.docID = docID
		}
	}

	// Replace any stale session sharing the same clientID cleanly.
	var replaced *CollabSession
	if prev, exists := r.members[clientID]; exists {
		replaced = prev
		delete(r.members, clientID)
		r.removeJoinSeq(clientID)
	}

	sess := &CollabSession{
		hub:         h,
		roomID:      roomID,
		clientID:    clientID,
		userID:      userID,
		displayName: displayName,
		transport:   transport,
		joinedAt:    now,
		role:        role,
		lastSeenAt:  now,
		onClose:     p.OnClose,
		sendCh:      make(chan []byte, h.cfg.MemberSendBuffer),
		doneCh:      make(chan struct{}),
	}
	r.members[clientID] = sess
	r.joinSeq = append(r.joinSeq, clientID)
	r.electLeaderLocked()

	// Snapshot frames to replay to the new joiner: buffered Sync updates + active peers' Awareness.
	replay := make([][]byte, 0, len(r.updates)+len(r.members))
	for _, u := range r.updates {
		replay = append(replay, u.frame)
	}
	for id, m := range r.members {
		if id == clientID {
			continue
		}
		m.mu.Lock()
		if len(m.lastAwareness) > 0 {
			cp := make([]byte, len(m.lastAwareness))
			copy(cp, m.lastAwareness)
			replay = append(replay, cp)
		}
		m.mu.Unlock()
	}

	// If another client is Leader, prompt it with an empty Sync Step 1 so it sends full Sync Step 2 state.
	var leaderToPrompt *CollabSession
	if r.leaderID != "" && r.leaderID != clientID {
		leaderToPrompt = r.members[r.leaderID]
	}

	status := h.buildRoomStatusLocked(roomID, r)
	h.mu.Unlock()

	if replaced != nil {
		replaced.terminate(false, websocket.StatusNormalClosure, "session replaced")
	}
	for _, f := range replay {
		sess.enqueue(f)
	}
	if leaderToPrompt != nil {
		leaderToPrompt.enqueue(EmptySyncStep1Frame())
	}

	return sess, status, nil
}

// GetOrJoinHTTP retrieves an existing HTTP-polled session or joins the room on demand.
func (h *CollabHub) GetOrJoinHTTP(ctx context.Context, p JoinParams) (*CollabSession, CollabRoomStatus, error) {
	roomID, err := NormalizeRoomID(p.RoomID)
	if err != nil {
		return nil, CollabRoomStatus{}, err
	}
	clientID := strings.TrimSpace(p.ClientID)
	if clientID != "" {
		h.mu.Lock()
		if r, ok := h.rooms[roomID]; ok {
			if sess, exists := r.members[clientID]; exists {
				role := normalizeCollabRole(p.Role)
				if h.cfg.RevokeChecker != nil {
					h.mu.Unlock()
					allowed, checkedRole := h.cfg.RevokeChecker(ctx, roomID, sess.userID)
					if !allowed {
						h.RevokeMember(roomID, sess.userID)
						return nil, CollabRoomStatus{}, ErrMemberRevoked
					}
					if checkedRole == CollabRoleEditor || checkedRole == CollabRoleViewer {
						role = checkedRole
					}
					h.mu.Lock()
					r, ok = h.rooms[roomID]
					if !ok {
						h.mu.Unlock()
						return h.Join(ctx, p)
					}
					sess, exists = r.members[clientID]
					if !exists {
						h.mu.Unlock()
						return h.Join(ctx, p)
					}
				}
				sess.mu.Lock()
				sess.role = role
				sess.lastSeenAt = time.Now().UTC()
				sess.mu.Unlock()
				r.electLeaderLocked()
				status := h.buildRoomStatusLocked(roomID, r)
				h.mu.Unlock()
				return sess, status, nil
			}
		}
		h.mu.Unlock()
	}
	p.Transport = "http"
	return h.Join(ctx, p)
}

// Leave removes a client session from its room, re-elects Leader if necessary, and schedules Cold eviction if empty.
func (h *CollabHub) Leave(roomID, clientID string) {
	roomID, err := NormalizeRoomID(roomID)
	if err != nil {
		return
	}
	var removed *CollabSession
	h.mu.Lock()
	r, ok := h.rooms[roomID]
	if ok {
		if m, exists := r.members[clientID]; exists {
			removed = m
			delete(r.members, clientID)
			r.removeJoinSeq(clientID)
			r.electLeaderLocked()
			if len(r.members) == 0 {
				h.scheduleColdEvictionLocked(r)
			}
		}
	}
	h.mu.Unlock()

	if removed != nil {
		removed.terminate(false, websocket.StatusNormalClosure, "client left room")
	}
}

// ProcessFrame validates frame size, outer y-protocols varuint type, and role RBAC, then relays transparently.
func (h *CollabHub) ProcessFrame(roomID, clientID string, frame []byte) (ParsedYFrame, uint64, error) {
	roomID, err := NormalizeRoomID(roomID)
	if err != nil {
		return ParsedYFrame{}, 0, err
	}
	if len(frame) == 0 {
		return ParsedYFrame{}, 0, ErrFrameEmpty
	}
	if len(frame) > h.cfg.MaxFrameBytes {
		return ParsedYFrame{}, 0, ErrFrameTooLarge
	}
	parsed, err := ParseYProtocolFrame(frame)
	if err != nil {
		return ParsedYFrame{}, 0, err
	}
	if parsed.MsgType == YMsgClusterControl {
		return parsed, 0, ErrFrameMalformed
	}

	var (
		targets        []*CollabSession
		replySelf      [][]byte
		seq            uint64
		deniedCB       func(roomID, clientID, userID string, frame ParsedYFrame)
		senderUID      string
		publishCluster bool
	)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return parsed, 0, ErrHubClosed
	}
	r, ok := h.rooms[roomID]
	if !ok {
		h.mu.Unlock()
		return parsed, 0, ErrRoomNotFound
	}
	sender, exists := r.members[clientID]
	if !exists {
		h.mu.Unlock()
		return parsed, 0, ErrMemberNotFound
	}

	sender.mu.Lock()
	role := sender.role
	revoked := sender.revoked || sender.closed
	senderUID = sender.userID
	sender.lastSeenAt = time.Now().UTC()
	sender.mu.Unlock()

	if revoked {
		h.mu.Unlock()
		return parsed, 0, ErrMemberRevoked
	}

	// Defense-in-depth RBAC guard: viewers MUST NEVER inject Sync Update or Sync Step 2 write frames.
	if role != CollabRoleEditor && parsed.IsWriteFrame() {
		r.rejectedWrite++
		deniedCB = h.cfg.OnPermissionDenied
		seq = r.updateSeq
		h.mu.Unlock()

		// Invoke audit callback before enqueuing the Auth frame so observers see the denial deterministically.
		if deniedCB != nil {
			deniedCB(roomID, clientID, senderUID, parsed)
		}
		// Inform offending viewer using standard y-protocols Auth permission-denied frame.
		sender.enqueue(EncodeYAuthPermissionDenied(ErrViewerWriteForbidden.Error()))
		return parsed, seq, ErrViewerWriteForbidden
	}

	switch parsed.MsgType {
	case YMsgSync:
		publishCluster = true
		switch parsed.SyncSub {
		case YSyncUpdate, YSyncStep2:
			r.updateSeq++
			seq = r.updateSeq
			r.dirty = true
			r.appendUpdateLocked(seq, frame, h.cfg.MaxBufferedUpdates, h.cfg.MaxBufferedBytes)
			for id, m := range r.members {
				if id != clientID {
					targets = append(targets, m)
				}
			}
		case YSyncStep1:
			// Relay Sync Step 1 to the Leader (or all other editors if Leader is not set / is sender).
			seq = r.updateSeq
			if r.leaderID != "" && r.leaderID != clientID {
				if leader, ok := r.members[r.leaderID]; ok {
					targets = append(targets, leader)
				}
			}
			if len(targets) == 0 {
				for id, m := range r.members {
					if id == clientID {
						continue
					}
					if m.Role() == CollabRoleEditor {
						targets = append(targets, m)
					}
				}
			}
		default:
			// Forward other Sync subtypes transparently without mutating buffer.
			seq = r.updateSeq
			for id, m := range r.members {
				if id != clientID {
					targets = append(targets, m)
				}
			}
		}

	case YMsgAwareness:
		publishCluster = true
		seq = r.updateSeq
		cp := make([]byte, len(frame))
		copy(cp, frame)
		sender.mu.Lock()
		sender.lastAwareness = cp
		sender.mu.Unlock()
		for id, m := range r.members {
			if id != clientID {
				targets = append(targets, m)
			}
		}

	case YMsgQueryAwareness:
		seq = r.updateSeq
		for id, m := range r.members {
			if id == clientID {
				continue
			}
			m.mu.Lock()
			if len(m.lastAwareness) > 0 {
				cp := make([]byte, len(m.lastAwareness))
				copy(cp, m.lastAwareness)
				replySelf = append(replySelf, cp)
			}
			m.mu.Unlock()
		}

	default:
		// Transparent relay for future extension message types (read-only safe).
		publishCluster = true
		seq = r.updateSeq
		for id, m := range r.members {
			if id != clientID {
				targets = append(targets, m)
			}
		}
	}
	h.mu.Unlock()

	for _, t := range targets {
		t.enqueue(frame)
	}
	for _, rf := range replySelf {
		sender.enqueue(rf)
	}
	if publishCluster && h.cfg.ClusterBus != nil {
		_ = h.cfg.ClusterBus.Publish(context.Background(), roomID, h.nodeID, frame)
	}
	return parsed, seq, nil
}

// RevokeMember immediately kicks and disconnects all active sessions for userID in roomID
// (or across all rooms if roomID is empty), re-electing the room Leader if needed, and
// broadcasts a cross-node revoke control event when a CollabClusterBus is configured.
// Returns the number of locally disconnected sessions.
func (h *CollabHub) RevokeMember(roomID, userID string) int {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return 0
	}
	rid := strings.TrimSpace(roomID)
	kicked := h.revokeMemberLocal(rid, uid)
	if h.cfg.ClusterBus != nil {
		pubRoom := rid
		if pubRoom == "" {
			pubRoom = CollabClusterControlRoom
		}
		_ = h.cfg.ClusterBus.Publish(context.Background(), pubRoom, h.nodeID, EncodeClusterRevokeFrame(rid, uid, "permission revoked"))
	}
	return kicked
}

func (h *CollabHub) revokeMemberLocal(rid, uid string) int {
	var kicked []*CollabSession
	h.mu.Lock()
	for id, r := range h.rooms {
		if rid != "" && id != rid {
			continue
		}
		changed := false
		for cid, m := range r.members {
			if m.userID == uid {
				kicked = append(kicked, m)
				delete(r.members, cid)
				r.removeJoinSeq(cid)
				changed = true
			}
		}
		if changed {
			r.electLeaderLocked()
			if len(r.members) == 0 {
				h.scheduleColdEvictionLocked(r)
			}
		}
	}
	h.mu.Unlock()

	for _, s := range kicked {
		s.terminate(true, WSClosePolicyRevoked, "permission revoked")
	}
	return len(kicked)
}

func (h *CollabHub) ensureClusterRoomSubscribed(roomID string) {
	if h.cfg.ClusterBus == nil {
		return
	}
	h.subMu.Lock()
	defer h.subMu.Unlock()
	if h.subClosed {
		return
	}
	if _, exists := h.roomUnsubs[roomID]; exists {
		return
	}
	unsub, err := h.cfg.ClusterBus.Subscribe(roomID, h.handleClusterMessage)
	if err == nil && unsub != nil {
		h.roomUnsubs[roomID] = unsub
	}
}

func (h *CollabHub) maybeUnsubscribeClusterRoom(roomID string) {
	if h.cfg.ClusterBus == nil {
		return
	}
	h.subMu.Lock()
	unsub, exists := h.roomUnsubs[roomID]
	if !exists {
		h.subMu.Unlock()
		return
	}
	// Lock order: subMu -> mu (never inverted).
	h.mu.RLock()
	_, stillActive := h.rooms[roomID]
	h.mu.RUnlock()
	if stillActive {
		h.subMu.Unlock()
		return
	}
	delete(h.roomUnsubs, roomID)
	h.subMu.Unlock()
	unsub()
}

func (h *CollabHub) unsubscribeAllClusterRooms() {
	if h.cfg.ClusterBus == nil {
		return
	}
	h.subMu.Lock()
	h.subClosed = true
	unsubs := make([]func(), 0, len(h.roomUnsubs)+1)
	if h.ctrlUnsub != nil {
		unsubs = append(unsubs, h.ctrlUnsub)
		h.ctrlUnsub = nil
	}
	for id, fn := range h.roomUnsubs {
		if fn != nil {
			unsubs = append(unsubs, fn)
		}
		delete(h.roomUnsubs, id)
	}
	h.subMu.Unlock()

	for _, fn := range unsubs {
		fn()
	}
}

// handleClusterMessage applies frames and revoke events received from remote HA replicas
// without re-publishing them back to the cluster bus (zero broadcast storms).
func (h *CollabHub) handleClusterMessage(roomID, originNodeID string, frame []byte) {
	if originNodeID == h.nodeID {
		return
	}
	if ctrl, ok := DecodeClusterControlFrame(frame); ok {
		if ctrl.Op == "revoke" && ctrl.UserID != "" {
			h.revokeMemberLocal(ctrl.RoomID, ctrl.UserID)
		}
		return
	}
	parsed, err := ParseYProtocolFrame(frame)
	if err != nil || parsed.MsgType == YMsgClusterControl {
		return
	}

	var targets []*CollabSession
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	r, ok := h.rooms[roomID]
	if !ok {
		h.mu.Unlock()
		return
	}
	switch parsed.MsgType {
	case YMsgSync:
		switch parsed.SyncSub {
		case YSyncUpdate, YSyncStep2:
			r.updateSeq++
			r.dirty = true
			r.appendUpdateLocked(r.updateSeq, frame, h.cfg.MaxBufferedUpdates, h.cfg.MaxBufferedBytes)
			for _, m := range r.members {
				targets = append(targets, m)
			}
		case YSyncStep1:
			if r.leaderID != "" {
				if leader, ok := r.members[r.leaderID]; ok {
					targets = append(targets, leader)
				}
			}
			if len(targets) == 0 {
				for _, m := range r.members {
					if m.Role() == CollabRoleEditor {
						targets = append(targets, m)
					}
				}
			}
		default:
			for _, m := range r.members {
				targets = append(targets, m)
			}
		}
	case YMsgAwareness:
		for _, m := range r.members {
			targets = append(targets, m)
		}
	default:
		for _, m := range r.members {
			targets = append(targets, m)
		}
	}
	h.mu.Unlock()

	for _, t := range targets {
		t.enqueue(frame)
	}
}

// MarkMaterialized records that a Hot room has flushed its snapshot back to cold .fdbdoc.md storage.
func (h *CollabHub) MarkMaterialized(ctx context.Context, roomID, docID string, docVersion int, contentHash string, clearBuffer bool) CollabRoomStatus {
	rid, err := NormalizeRoomID(roomID)
	if err != nil {
		return CollabRoomStatus{RoomID: roomID, State: CollabStateCold, IdleTimeoutMS: h.cfg.IdleTimeout.Milliseconds()}
	}
	now := time.Now().UTC()
	var (
		ev      *CollabFlushEvent
		status  CollabRoomStatus
		flushCB func(context.Context, CollabFlushEvent)
	)
	h.mu.Lock()
	flushCB = h.cfg.FlushCallback
	r, ok := h.rooms[rid]
	if ok {
		ev = &CollabFlushEvent{
			RoomID:               r.roomID,
			DocID:                docID,
			Reason:               "materialize",
			PreviousState:        r.state,
			NextState:            r.state,
			BufferedUpdateCount:  len(r.updates),
			BufferedBytes:        r.bufferedBytes,
			UpdateSeq:            r.updateSeq,
			Dirty:                r.dirty,
			LastMaterializedVer:  docVersion,
			LastMaterializedHash: contentHash,
			FlushedAt:            now,
		}
		if docID != "" {
			r.docID = docID
		}
		r.dirty = false
		r.lastMaterializedAt = now
		r.lastMaterializedVer = docVersion
		r.lastMaterializedHash = contentHash
		if clearBuffer {
			r.updates = nil
			r.bufferedBytes = 0
		}
		status = h.buildRoomStatusLocked(rid, r)
	} else {
		status = CollabRoomStatus{
			RoomID:               rid,
			DocID:                docID,
			State:                CollabStateCold,
			Members:              []CollabMemberInfo{},
			LastMaterializedAt:   now.Format(time.RFC3339),
			LastMaterializedVer:  docVersion,
			LastMaterializedHash: contentHash,
			IdleTimeoutMS:        h.cfg.IdleTimeout.Milliseconds(),
		}
		ev = &CollabFlushEvent{
			RoomID:               rid,
			DocID:                docID,
			Reason:               "materialize",
			PreviousState:        CollabStateCold,
			NextState:            CollabStateCold,
			LastMaterializedVer:  docVersion,
			LastMaterializedHash: contentHash,
			FlushedAt:            now,
		}
	}
	h.mu.Unlock()

	if flushCB != nil && ev != nil {
		flushCB(ctx, *ev)
	}
	return status
}

// RoomStatus returns the current Hot/Cold state, Leader, and online Presence for roomID.
func (h *CollabHub) RoomStatus(roomID string) CollabRoomStatus {
	rid, err := NormalizeRoomID(roomID)
	if err != nil {
		return CollabRoomStatus{RoomID: roomID, State: CollabStateCold, Members: []CollabMemberInfo{}, IdleTimeoutMS: h.cfg.IdleTimeout.Milliseconds()}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	r, ok := h.rooms[rid]
	if !ok {
		return CollabRoomStatus{
			RoomID:        rid,
			DocID:         rid,
			State:         CollabStateCold,
			Members:       []CollabMemberInfo{},
			IdleTimeoutMS: h.cfg.IdleTimeout.Milliseconds(),
		}
	}
	return h.buildRoomStatusLocked(rid, r)
}

// ActiveRoomCount returns the number of Hot rooms currently retained in memory.
func (h *CollabHub) ActiveRoomCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.rooms)
}

// UpdatesSince returns buffered Sync updates with seq > sinceSeq (for HTTP polling fallback).
func (h *CollabHub) UpdatesSince(roomID string, sinceSeq uint64) ([][]byte, uint64) {
	rid, err := NormalizeRoomID(roomID)
	if err != nil {
		return nil, 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	r, ok := h.rooms[rid]
	if !ok {
		return nil, 0
	}
	var out [][]byte
	for _, u := range r.updates {
		if u.seq > sinceSeq {
			cp := make([]byte, len(u.frame))
			copy(cp, u.frame)
			out = append(out, cp)
		}
	}
	return out, r.updateSeq
}

// ServeWS upgrades an HTTP request to a binary WebSocket transparent relay session.
func (h *CollabHub) ServeWS(w http.ResponseWriter, r *http.Request, p JoinParams) {
	roomID, err := NormalizeRoomID(p.RoomID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p.RoomID = roomID
	p.Transport = "ws"

	// Pre-check revocation before upgrading WebSocket.
	if h.cfg.RevokeChecker != nil {
		allowed, checkedRole := h.cfg.RevokeChecker(r.Context(), roomID, p.UserID)
		if !allowed {
			http.Error(w, ErrMemberRevoked.Error(), http.StatusForbidden)
			return
		}
		if checkedRole == CollabRoleEditor || checkedRole == CollabRoleViewer {
			p.Role = checkedRole
		}
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"*"},
	})
	if err != nil {
		return
	}
	// Allow reading slightly above MaxCollabFrameBytes so we can explicitly detect > 2 MiB and close cleanly.
	conn.SetReadLimit(int64(h.cfg.MaxFrameBytes) + 1024)

	connCtx, cancelConn := context.WithCancel(r.Context())
	defer cancelConn()

	var closeOnce sync.Once
	closeWS := func(code websocket.StatusCode, reason string) {
		closeOnce.Do(func() {
			// Run conn.Close asynchronously so RevokeMember never stalls on slow peers while
			// still transmitting the exact WebSocket close status (e.g. 4403) in sub-millisecond time.
			go func() {
				_ = conn.Close(code, reason)
				cancelConn()
			}()
		})
	}
	p.OnClose = closeWS

	sess, _, err := h.Join(connCtx, p)
	if err != nil {
		closeWS(WSClosePolicyRevoked, err.Error())
		return
	}
	defer h.Leave(roomID, sess.ClientID())

	// Periodic ACL re-validation goroutine (for external RevokeChecker).
	if h.cfg.RevokeChecker != nil {
		go func() {
			ticker := time.NewTicker(h.cfg.RevocationCheckInterval)
			defer ticker.Stop()
			for {
				select {
				case <-connCtx.Done():
					return
				case <-sess.Done():
					return
				case <-ticker.C:
					allowed, checkedRole := h.cfg.RevokeChecker(connCtx, roomID, sess.UserID())
					if !allowed {
						h.RevokeMember(roomID, sess.UserID())
						return
					}
					if checkedRole == CollabRoleEditor || checkedRole == CollabRoleViewer {
						h.updateSessionRole(roomID, sess.ClientID(), checkedRole)
					}
				}
			}
		}()
	}

	// Write pump: relays outbound binary frames to the WS peer.
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		for {
			select {
			case <-connCtx.Done():
				return
			case <-sess.Done():
				return
			case frame := <-sess.SendChan():
				wCtx, wCancel := context.WithTimeout(connCtx, 10*time.Second)
				wErr := conn.Write(wCtx, websocket.MessageBinary, frame)
				wCancel()
				if wErr != nil {
					closeWS(websocket.StatusGoingAway, "write failed")
					return
				}
			}
		}
	}()

	// Read pump: reads incoming binary y-protocols frames and forwards through hub.
	for {
		msgType, data, rErr := conn.Read(connCtx)
		if rErr != nil {
			if strings.Contains(strings.ToLower(rErr.Error()), "read limited") {
				closeWS(websocket.StatusMessageTooBig, ErrFrameTooLarge.Error())
			} else {
				closeWS(websocket.StatusNormalClosure, "closed")
			}
			break
		}
		if msgType != websocket.MessageBinary {
			// Accept base64-encoded text frames gracefully for text-only bridges, or reject invalid payload.
			dec, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
			if decErr != nil {
				continue
			}
			data = dec
		}
		if len(data) > h.cfg.MaxFrameBytes {
			closeWS(websocket.StatusMessageTooBig, ErrFrameTooLarge.Error())
			break
		}
		if _, _, pErr := h.ProcessFrame(roomID, sess.ClientID(), data); pErr != nil {
			if errors.Is(pErr, ErrFrameTooLarge) {
				closeWS(websocket.StatusMessageTooBig, pErr.Error())
				break
			}
			if errors.Is(pErr, ErrMemberRevoked) {
				closeWS(WSClosePolicyRevoked, pErr.Error())
				break
			}
			// For ErrViewerWriteForbidden, hub already enqueued a y-protocols Auth permission-denied frame
			// back to the viewer; keep the read-only stream alive while continuing to block writes.
		}
	}

	<-writeDone
}

func (h *CollabHub) updateSessionRole(roomID, clientID string, role CollabRole) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.rooms[roomID]
	if !ok {
		return
	}
	sess, ok := r.members[clientID]
	if !ok {
		return
	}
	sess.mu.Lock()
	sess.role = role
	sess.mu.Unlock()
	r.electLeaderLocked()
}

func (h *CollabHub) scheduleColdEvictionLocked(r *collabRoom) {
	if r.idleTimer != nil {
		r.idleTimer.Stop()
	}
	r.evictGen++
	gen := r.evictGen
	roomID := r.roomID
	r.idleTimer = time.AfterFunc(h.cfg.IdleTimeout, func() {
		h.evictIfIdle(roomID, gen)
	})
}

func (h *CollabHub) evictIfIdle(roomID string, expectedGen uint64) {
	var (
		ev      *CollabFlushEvent
		flushCB func(context.Context, CollabFlushEvent)
	)
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	r, ok := h.rooms[roomID]
	if !ok || r.evictGen != expectedGen || len(r.members) > 0 {
		h.mu.Unlock()
		return
	}
	flushCB = h.cfg.FlushCallback
	ev = &CollabFlushEvent{
		RoomID:               r.roomID,
		DocID:                r.docID,
		Reason:               "idle_evict",
		PreviousState:        r.state,
		NextState:            CollabStateCold,
		BufferedUpdateCount:  len(r.updates),
		BufferedBytes:        r.bufferedBytes,
		UpdateSeq:            r.updateSeq,
		Dirty:                r.dirty,
		LastMaterializedVer:  r.lastMaterializedVer,
		LastMaterializedHash: r.lastMaterializedHash,
		FlushedAt:            time.Now().UTC(),
	}
	// Release all buffered frames and remove room entry completely to reclaim memory.
	r.state = CollabStateCold
	r.updates = nil
	r.bufferedBytes = 0
	r.idleTimer = nil
	delete(h.rooms, roomID)
	h.mu.Unlock()

	h.maybeUnsubscribeClusterRoom(roomID)

	if flushCB != nil && ev != nil {
		flushCB(context.Background(), *ev)
	}
}

func (r *collabRoom) removeJoinSeq(clientID string) {
	for i, id := range r.joinSeq {
		if id == clientID {
			r.joinSeq = append(r.joinSeq[:i], r.joinSeq[i+1:]...)
			return
		}
	}
}

func (r *collabRoom) electLeaderLocked() {
	// Keep existing Leader if still present and still an editor.
	if r.leaderID != "" {
		if m, ok := r.members[r.leaderID]; ok && m.Role() == CollabRoleEditor {
			return
		}
	}
	r.leaderID = ""
	for _, cid := range r.joinSeq {
		if m, ok := r.members[cid]; ok && m.Role() == CollabRoleEditor {
			r.leaderID = cid
			return
		}
	}
}

func (r *collabRoom) appendUpdateLocked(seq uint64, frame []byte, maxCount, maxBytes int) {
	cp := make([]byte, len(frame))
	copy(cp, frame)
	r.updates = append(r.updates, bufferedUpdate{seq: seq, frame: cp})
	r.bufferedBytes += len(cp)
	for len(r.updates) > maxCount || (len(r.updates) > 1 && r.bufferedBytes > maxBytes) {
		r.bufferedBytes -= len(r.updates[0].frame)
		r.updates[0].frame = nil
		r.updates = r.updates[1:]
	}
}

func (h *CollabHub) buildRoomStatusLocked(roomID string, r *collabRoom) CollabRoomStatus {
	members := make([]CollabMemberInfo, 0, len(r.members))
	leaderUserID := ""
	for _, m := range r.members {
		m.mu.Lock()
		isLeader := m.clientID == r.leaderID
		if isLeader {
			leaderUserID = m.userID
		}
		members = append(members, CollabMemberInfo{
			ClientID:    m.clientID,
			UserID:      m.userID,
			DisplayName: m.displayName,
			Role:        m.role,
			IsLeader:    isLeader,
			Transport:   m.transport,
			JoinedAt:    m.joinedAt,
			LastSeenAt:  m.lastSeenAt,
		})
		m.mu.Unlock()
	}
	sort.Slice(members, func(i, j int) bool {
		if members[i].JoinedAt.Equal(members[j].JoinedAt) {
			return members[i].ClientID < members[j].ClientID
		}
		return members[i].JoinedAt.Before(members[j].JoinedAt)
	})
	lastMat := ""
	if !r.lastMaterializedAt.IsZero() {
		lastMat = r.lastMaterializedAt.Format(time.RFC3339)
	}
	return CollabRoomStatus{
		RoomID:               roomID,
		DocID:                r.docID,
		State:                r.state,
		LeaderID:             r.leaderID,
		LeaderUserID:         leaderUserID,
		MemberCount:          len(members),
		Members:              members,
		BufferedUpdates:      len(r.updates),
		BufferedBytes:        r.bufferedBytes,
		UpdateSeq:            r.updateSeq,
		RejectedWrites:       r.rejectedWrite,
		Dirty:                r.dirty,
		LastMaterializedAt:   lastMat,
		LastMaterializedVer:  r.lastMaterializedVer,
		LastMaterializedHash: r.lastMaterializedHash,
		IdleTimeoutMS:        h.cfg.IdleTimeout.Milliseconds(),
	}
}

func normalizeCollabRole(role CollabRole) CollabRole {
	switch strings.ToLower(strings.TrimSpace(string(role))) {
	case string(CollabRoleEditor), "admin", "member", "write":
		return CollabRoleEditor
	default:
		return CollabRoleViewer
	}
}
