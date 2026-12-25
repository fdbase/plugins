// Package main implements the zero-Redis multi-replica HA collaboration cluster bus
// for ext-doc, adhering to the FDBase PostgreSQL 17 LISTEN/NOTIFY constitution.
//
// Architecture:
//   - CollabClusterBus defines a minimal, orthogonal Publish / Subscribe / Close contract.
//   - InMemoryClusterBus provides a race-free local cluster bus for multi-node HA testing.
//   - PGListenNotifyBus adapts PostgreSQL 17 LISTEN/NOTIFY via injected transport callbacks
//     (zero external SQL driver dependencies, pure Apache-2.0, CGO_ENABLED=0):
//       * Strictly caps every PG NOTIFY payload at <= 7,500 bytes (PG17 8KB hard limit).
//       * Offloads larger frames to app_doc snapshot storage and broadcasts compact pointers.
//       * Tags every message with origin_node_id to eliminate loopback / broadcast storms.
//       * Relays cross-node RevokeMember control events to terminate remote sessions (WS 4403).
//
// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd. and FDBase Contributors.
// Licensed under the Apache License, Version 2.0.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultPGNotifyChannel is the default PostgreSQL 17 LISTEN/NOTIFY channel for ext-doc HA sync.
	DefaultPGNotifyChannel = "fdbase_ext_doc_collab"

	// MaxPGNotifyPayloadBytes strictly bounds every PG17 NOTIFY payload at <= 7,500 bytes
	// to stay safely below PostgreSQL's 8,000-byte NOTIFY payload limit.
	MaxPGNotifyPayloadBytes = 7500

	// CollabClusterControlRoom routes cluster-wide control events (such as global empty-room revokes).
	CollabClusterControlRoom = "__control__"

	// CollabClusterWildcardRoom subscribes a handler to all rooms published on a bus.
	CollabClusterWildcardRoom = "*"

	// YMsgClusterControl is a private internal cluster bus varuint message type (127),
	// never accepted from external WebSocket clients and never forwarded to clients.
	YMsgClusterControl uint64 = 127
)

var (
	// ErrClusterBusClosed is returned when publishing or subscribing on a closed cluster bus.
	ErrClusterBusClosed = errors.New("collab cluster bus is closed")

	// ErrPGNotifyPayloadTooLarge is returned when a frame exceeds the 7,500 B PG17 NOTIFY limit
	// and cannot be offloaded to an AppDocSnapshotStore.
	ErrPGNotifyPayloadTooLarge = errors.New("pg notify payload exceeds 7500 byte limit and snapshot store is unavailable")

	// ErrClusterInvalidArgument is returned for invalid bus configuration or arguments.
	ErrClusterInvalidArgument = errors.New("invalid collab cluster bus argument")
)

var globalCollabNodeSeq atomic.Uint64

func generateCollabNodeID() string {
	return fmt.Sprintf("node_%d_%d", time.Now().UTC().UnixNano(), globalCollabNodeSeq.Add(1))
}

// CollabClusterHandler receives a binary frame or cluster control frame published by another node.
type CollabClusterHandler func(roomID, originNodeID string, frame []byte)

// CollabClusterBus abstracts cross-replica pub/sub for ext-doc collaboration hubs.
type CollabClusterBus interface {
	Publish(ctx context.Context, roomID, originNodeID string, frame []byte) error
	Subscribe(roomID string, handler CollabClusterHandler) (unsubscribe func(), err error)
	Close() error
}

// ClusterControlPayload is the internal JSON payload carried inside YMsgClusterControl frames.
type ClusterControlPayload struct {
	Op     string `json:"op"`
	RoomID string `json:"room_id,omitempty"`
	UserID string `json:"user_id,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// EncodeClusterRevokeFrame encodes an internal cross-node revoke control frame.
func EncodeClusterRevokeFrame(roomID, userID, reason string) []byte {
	payload, _ := json.Marshal(ClusterControlPayload{
		Op:     "revoke",
		RoomID: strings.TrimSpace(roomID),
		UserID: strings.TrimSpace(userID),
		Reason: strings.TrimSpace(reason),
	})
	return BuildYProtocolFrame(YMsgClusterControl, nil, payload)
}

// DecodeClusterControlFrame decodes an internal cluster control frame if present.
func DecodeClusterControlFrame(frame []byte) (ClusterControlPayload, bool) {
	if len(frame) < 2 {
		return ClusterControlPayload{}, false
	}
	msgType, n, err := DecodeVarUint(frame)
	if err != nil || msgType != YMsgClusterControl {
		return ClusterControlPayload{}, false
	}
	var ctrl ClusterControlPayload
	if err := json.Unmarshal(frame[n:], &ctrl); err != nil || ctrl.Op == "" {
		return ClusterControlPayload{}, false
	}
	return ctrl, true
}

// --- 1. InMemoryClusterBus ---

// InMemoryClusterBus is a lock-safe in-process CollabClusterBus for multi-node HA verification and testing.
type InMemoryClusterBus struct {
	mu     sync.RWMutex
	closed bool
	nextID uint64
	subs   map[string]map[uint64]CollabClusterHandler
}

// NewInMemoryClusterBus creates an in-memory multi-node collaboration bus.
func NewInMemoryClusterBus() *InMemoryClusterBus {
	return &InMemoryClusterBus{
		subs: make(map[string]map[uint64]CollabClusterHandler),
	}
}

// Publish broadcasts frame to all subscribers of roomID (and wildcard "*" subscribers).
func (b *InMemoryClusterBus) Publish(ctx context.Context, roomID, originNodeID string, frame []byte) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if len(frame) == 0 {
		return ErrFrameEmpty
	}
	if len(frame) > MaxCollabFrameBytes {
		return ErrFrameTooLarge
	}

	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return ErrClusterBusClosed
	}
	var handlers []CollabClusterHandler
	if roomSubs := b.subs[roomID]; len(roomSubs) > 0 {
		handlers = make([]CollabClusterHandler, 0, len(roomSubs))
		for _, h := range roomSubs {
			handlers = append(handlers, h)
		}
	}
	if roomID != CollabClusterWildcardRoom {
		if wildSubs := b.subs[CollabClusterWildcardRoom]; len(wildSubs) > 0 {
			for _, h := range wildSubs {
				handlers = append(handlers, h)
			}
		}
	}
	b.mu.RUnlock()

	for _, h := range handlers {
		cp := make([]byte, len(frame))
		copy(cp, frame)
		h(roomID, originNodeID, cp)
	}
	return nil
}

// Subscribe registers handler for roomID (or "*" for all rooms) and returns an idempotent unsubscribe callback.
func (b *InMemoryClusterBus) Subscribe(roomID string, handler CollabClusterHandler) (func(), error) {
	if handler == nil {
		return nil, fmt.Errorf("%w: nil handler", ErrClusterInvalidArgument)
	}
	rid := strings.TrimSpace(roomID)
	if rid == "" {
		rid = CollabClusterWildcardRoom
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, ErrClusterBusClosed
	}
	b.nextID++
	subID := b.nextID
	if b.subs[rid] == nil {
		b.subs[rid] = make(map[uint64]CollabClusterHandler)
	}
	b.subs[rid][subID] = handler
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			if m := b.subs[rid]; m != nil {
				delete(m, subID)
				if len(m) == 0 {
					delete(b.subs, rid)
				}
			}
			b.mu.Unlock()
		})
	}, nil
}

// Close shuts down the bus and clears all subscriptions.
func (b *InMemoryClusterBus) Close() error {
	b.mu.Lock()
	b.closed = true
	b.subs = make(map[string]map[uint64]CollabClusterHandler)
	b.mu.Unlock()
	return nil
}

// --- 2. PGListenNotifyBus (PostgreSQL 17 LISTEN/NOTIFY + app_doc Snapshot Pointer Offload) ---

// PGNotifyTransport injects PostgreSQL 17 pg_notify / LISTEN operations without external driver dependencies.
type PGNotifyTransport interface {
	Notify(ctx context.Context, channel, payload string) error
	Listen(ctx context.Context, channel string, onPayload func(payload string)) (stop func() error, err error)
}

// AppDocSnapshotStore offloads oversized frames (> 7,500 B PG NOTIFY budget) into PostgreSQL app_doc storage.
type AppDocSnapshotStore interface {
	SaveFrameSnapshot(ctx context.Context, roomID, originNodeID string, frame []byte) (snapshotRef string, err error)
	LoadFrameSnapshot(ctx context.Context, roomID, snapshotRef string) ([]byte, error)
}

// PGNotifyEnvelope is the compact wire JSON sent over PostgreSQL 17 NOTIFY (always <= 7,500 bytes).
type PGNotifyEnvelope struct {
	Version      int    `json:"v"`
	Kind         string `json:"k"`             // "frame" | "snapshot_ref" | "revoke"
	RoomID       string `json:"r"`
	OriginNodeID string `json:"n"`
	FrameBase64  string `json:"f,omitempty"`
	SnapshotRef  string `json:"ref,omitempty"`
	SnapshotSize int    `json:"sz,omitempty"`
	RevokeUserID string `json:"u,omitempty"`
	RevokeReason string `json:"rsn,omitempty"`
}

// PGListenNotifyBusConfig configures a PostgreSQL 17 LISTEN/NOTIFY collaboration bus adapter.
type PGListenNotifyBusConfig struct {
	Channel         string
	LocalNodeID     string
	MaxPayloadBytes int
	Transport       PGNotifyTransport
	SnapshotStore   AppDocSnapshotStore
}

// PGListenNotifyStats exposes operational counters for observability and testing.
type PGListenNotifyStats struct {
	InlinePublished      uint64
	SnapshotRefPublished uint64
	RevokesPublished     uint64
	SnapshotLoads        uint64
	LoopbackFiltered     uint64
	OversizedRejected    uint64
	DecodeErrors         uint64
}

// PGListenNotifyBus implements CollabClusterBus over PostgreSQL 17 LISTEN/NOTIFY with strict 7,500 B
// payload enforcement, app_doc snapshot pointer offload for large frames, origin_node_id anti-loopback,
// and cross-node revoke broadcasts.
type PGListenNotifyBus struct {
	channel         string
	localNodeID     string
	maxPayloadBytes int
	transport       PGNotifyTransport
	snapshotStore   AppDocSnapshotStore

	mu         sync.RWMutex
	closed     bool
	stopListen func() error
	nextID     uint64
	subs       map[string]map[uint64]CollabClusterHandler

	inlinePublished      atomic.Uint64
	snapshotRefPublished atomic.Uint64
	revokesPublished     atomic.Uint64
	snapshotLoads        atomic.Uint64
	loopbackFiltered     atomic.Uint64
	oversizedRejected    atomic.Uint64
	decodeErrors         atomic.Uint64
}

// NewPGListenNotifyBus creates and starts listening on a PostgreSQL 17 LISTEN/NOTIFY collaboration bus.
func NewPGListenNotifyBus(ctx context.Context, cfg PGListenNotifyBusConfig) (*PGListenNotifyBus, error) {
	if cfg.Transport == nil {
		return nil, fmt.Errorf("%w: PGNotifyTransport is required", ErrClusterInvalidArgument)
	}
	ch := strings.TrimSpace(cfg.Channel)
	if ch == "" {
		ch = DefaultPGNotifyChannel
	}
	maxBytes := cfg.MaxPayloadBytes
	if maxBytes <= 0 || maxBytes > MaxPGNotifyPayloadBytes {
		maxBytes = MaxPGNotifyPayloadBytes
	}
	nodeID := strings.TrimSpace(cfg.LocalNodeID)
	if nodeID == "" {
		nodeID = generateCollabNodeID()
	}

	b := &PGListenNotifyBus{
		channel:         ch,
		localNodeID:     nodeID,
		maxPayloadBytes: maxBytes,
		transport:       cfg.Transport,
		snapshotStore:   cfg.SnapshotStore,
		subs:            make(map[string]map[uint64]CollabClusterHandler),
	}

	if ctx == nil {
		ctx = context.Background()
	}
	stop, err := cfg.Transport.Listen(ctx, ch, b.HandleNotification)
	if err != nil {
		return nil, fmt.Errorf("pg listen %q: %w", ch, err)
	}
	b.stopListen = stop
	return b, nil
}

// Channel returns the PostgreSQL LISTEN/NOTIFY channel name.
func (b *PGListenNotifyBus) Channel() string { return b.channel }

// LocalNodeID returns the node identifier used for origin_node_id loopback filtering.
func (b *PGListenNotifyBus) LocalNodeID() string { return b.localNodeID }

// Stats returns a snapshot of PGListenNotifyBus telemetry counters.
func (b *PGListenNotifyBus) Stats() PGListenNotifyStats {
	return PGListenNotifyStats{
		InlinePublished:      b.inlinePublished.Load(),
		SnapshotRefPublished: b.snapshotRefPublished.Load(),
		RevokesPublished:     b.revokesPublished.Load(),
		SnapshotLoads:        b.snapshotLoads.Load(),
		LoopbackFiltered:     b.loopbackFiltered.Load(),
		OversizedRejected:    b.oversizedRejected.Load(),
		DecodeErrors:         b.decodeErrors.Load(),
	}
}

// Publish encodes frame into a PGNotifyEnvelope strictly <= 7,500 bytes (offloading large frames to
// AppDocSnapshotStore as a snapshot_ref pointer) and sends it via PostgreSQL NOTIFY.
func (b *PGListenNotifyBus) Publish(ctx context.Context, roomID, originNodeID string, frame []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(frame) == 0 {
		return ErrFrameEmpty
	}
	if len(frame) > MaxCollabFrameBytes {
		return ErrFrameTooLarge
	}

	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	if closed {
		return ErrClusterBusClosed
	}

	origin := strings.TrimSpace(originNodeID)
	if origin == "" {
		origin = b.localNodeID
	}

	// 1. Cross-node revoke control frame -> compact "revoke" NOTIFY envelope.
	if ctrl, ok := DecodeClusterControlFrame(frame); ok && ctrl.Op == "revoke" {
		targetRoom := ctrl.RoomID
		if targetRoom == "" {
			targetRoom = roomID
		}
		env := PGNotifyEnvelope{
			Version:      1,
			Kind:         "revoke",
			RoomID:       targetRoom,
			OriginNodeID: origin,
			RevokeUserID: ctrl.UserID,
			RevokeReason: ctrl.Reason,
		}
		raw, err := json.Marshal(env)
		if err != nil {
			return err
		}
		if len(raw) > b.maxPayloadBytes {
			b.oversizedRejected.Add(1)
			return ErrPGNotifyPayloadTooLarge
		}
		if err := b.transport.Notify(ctx, b.channel, string(raw)); err != nil {
			return err
		}
		b.revokesPublished.Add(1)
		return nil
	}

	// 2. Try inline frame envelope first; verify strictly <= 7,500 B PG17 budget.
	inlineEnv := PGNotifyEnvelope{
		Version:      1,
		Kind:         "frame",
		RoomID:       roomID,
		OriginNodeID: origin,
		FrameBase64:  base64.StdEncoding.EncodeToString(frame),
	}
	inlineRaw, err := json.Marshal(inlineEnv)
	if err != nil {
		return err
	}
	if len(inlineRaw) <= b.maxPayloadBytes {
		if err := b.transport.Notify(ctx, b.channel, string(inlineRaw)); err != nil {
			return err
		}
		b.inlinePublished.Add(1)
		return nil
	}

	// 3. Frame exceeds 7,500 B PG17 NOTIFY budget -> offload to app_doc snapshot store and broadcast pointer.
	if b.snapshotStore == nil {
		b.oversizedRejected.Add(1)
		return ErrPGNotifyPayloadTooLarge
	}
	ref, err := b.snapshotStore.SaveFrameSnapshot(ctx, roomID, origin, frame)
	if err != nil {
		return fmt.Errorf("offload app_doc snapshot: %w", err)
	}
	ptrEnv := PGNotifyEnvelope{
		Version:      1,
		Kind:         "snapshot_ref",
		RoomID:       roomID,
		OriginNodeID: origin,
		SnapshotRef:  ref,
		SnapshotSize: len(frame),
	}
	ptrRaw, err := json.Marshal(ptrEnv)
	if err != nil {
		return err
	}
	if len(ptrRaw) > b.maxPayloadBytes {
		b.oversizedRejected.Add(1)
		return ErrPGNotifyPayloadTooLarge
	}
	if err := b.transport.Notify(ctx, b.channel, string(ptrRaw)); err != nil {
		return err
	}
	b.snapshotRefPublished.Add(1)
	return nil
}

// HandleNotification processes one incoming PostgreSQL NOTIFY payload string, filtering self-origin
// loopback notifications, resolving app_doc snapshot pointers, and dispatching to matching subscribers.
func (b *PGListenNotifyBus) HandleNotification(payload string) {
	if len(payload) == 0 || len(payload) > b.maxPayloadBytes {
		b.decodeErrors.Add(1)
		return
	}
	var env PGNotifyEnvelope
	if err := json.Unmarshal([]byte(payload), &env); err != nil || env.Version != 1 {
		b.decodeErrors.Add(1)
		return
	}

	// Strict origin_node_id anti-loopback guard: never echo our own PG NOTIFY back to local rooms.
	if b.localNodeID != "" && env.OriginNodeID == b.localNodeID {
		b.loopbackFiltered.Add(1)
		return
	}

	var (
		frame   []byte
		routeID = env.RoomID
	)
	switch env.Kind {
	case "frame":
		dec, err := base64.StdEncoding.DecodeString(env.FrameBase64)
		if err != nil || len(dec) == 0 || len(dec) > MaxCollabFrameBytes {
			b.decodeErrors.Add(1)
			return
		}
		frame = dec

	case "snapshot_ref":
		if b.snapshotStore == nil || strings.TrimSpace(env.SnapshotRef) == "" {
			b.decodeErrors.Add(1)
			return
		}
		loaded, err := b.snapshotStore.LoadFrameSnapshot(context.Background(), env.RoomID, env.SnapshotRef)
		if err != nil || len(loaded) == 0 || len(loaded) > MaxCollabFrameBytes {
			b.decodeErrors.Add(1)
			return
		}
		b.snapshotLoads.Add(1)
		frame = loaded

	case "revoke":
		if strings.TrimSpace(env.RevokeUserID) == "" {
			b.decodeErrors.Add(1)
			return
		}
		ctrlRoom := env.RoomID
		if ctrlRoom == CollabClusterControlRoom {
			ctrlRoom = ""
		}
		frame = EncodeClusterRevokeFrame(ctrlRoom, env.RevokeUserID, env.RevokeReason)
		if routeID == "" {
			routeID = CollabClusterControlRoom
		}

	default:
		b.decodeErrors.Add(1)
		return
	}

	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return
	}
	var handlers []CollabClusterHandler
	if roomSubs := b.subs[routeID]; len(roomSubs) > 0 {
		handlers = make([]CollabClusterHandler, 0, len(roomSubs))
		for _, h := range roomSubs {
			handlers = append(handlers, h)
		}
	}
	if routeID != CollabClusterWildcardRoom {
		if wildSubs := b.subs[CollabClusterWildcardRoom]; len(wildSubs) > 0 {
			for _, h := range wildSubs {
				handlers = append(handlers, h)
			}
		}
	}
	b.mu.RUnlock()

	for _, h := range handlers {
		cp := make([]byte, len(frame))
		copy(cp, frame)
		h(routeID, env.OriginNodeID, cp)
	}
}

// Subscribe registers handler for roomID (or "*" for all rooms).
func (b *PGListenNotifyBus) Subscribe(roomID string, handler CollabClusterHandler) (func(), error) {
	if handler == nil {
		return nil, fmt.Errorf("%w: nil handler", ErrClusterInvalidArgument)
	}
	rid := strings.TrimSpace(roomID)
	if rid == "" {
		rid = CollabClusterWildcardRoom
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, ErrClusterBusClosed
	}
	b.nextID++
	subID := b.nextID
	if b.subs[rid] == nil {
		b.subs[rid] = make(map[uint64]CollabClusterHandler)
	}
	b.subs[rid][subID] = handler
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			if m := b.subs[rid]; m != nil {
				delete(m, subID)
				if len(m) == 0 {
					delete(b.subs, rid)
				}
			}
			b.mu.Unlock()
		})
	}, nil
}

// Close unsubscribes the underlying PG listener and clears local handlers.
func (b *PGListenNotifyBus) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	stop := b.stopListen
	b.stopListen = nil
	b.subs = make(map[string]map[uint64]CollabClusterHandler)
	b.mu.Unlock()

	if stop != nil {
		return stop()
	}
	return nil
}

// PGCallbackTransport adapts arbitrary SQL Exec/Listen functions (e.g. database/sql or pgx)
// into PGNotifyTransport without adding any third-party driver imports to ext-doc.
type PGCallbackTransport struct {
	ExecNotify func(ctx context.Context, query string, channel, payload string) error
	ListenFn   func(ctx context.Context, channel string, onPayload func(payload string)) (func() error, error)
}

// Notify runs PostgreSQL `SELECT pg_notify($1, $2)` via the injected ExecNotify callback.
func (t *PGCallbackTransport) Notify(ctx context.Context, channel, payload string) error {
	if t == nil || t.ExecNotify == nil {
		return fmt.Errorf("%w: ExecNotify callback is nil", ErrClusterInvalidArgument)
	}
	return t.ExecNotify(ctx, "SELECT pg_notify($1, $2)", channel, payload)
}

// Listen attaches to the PostgreSQL LISTEN loop via the injected ListenFn callback.
func (t *PGCallbackTransport) Listen(ctx context.Context, channel string, onPayload func(payload string)) (func() error, error) {
	if t == nil || t.ListenFn == nil {
		return func() error { return nil }, nil
	}
	return t.ListenFn(ctx, channel, onPayload)
}

// InMemoryAppDocSnapshotStore is a thread-safe reference AppDocSnapshotStore for testing and local HA setups.
type InMemoryAppDocSnapshotStore struct {
	mu    sync.RWMutex
	seq   uint64
	blobs map[string][]byte
}

// NewInMemoryAppDocSnapshotStore creates an in-memory app_doc frame snapshot store.
func NewInMemoryAppDocSnapshotStore() *InMemoryAppDocSnapshotStore {
	return &InMemoryAppDocSnapshotStore{
		blobs: make(map[string][]byte),
	}
}

// SaveFrameSnapshot stores a copy of frame and returns its compact app_doc snapshot pointer key.
func (s *InMemoryAppDocSnapshotStore) SaveFrameSnapshot(_ context.Context, roomID, originNodeID string, frame []byte) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	ref := fmt.Sprintf("app_doc://%s/snap_%d", roomID, s.seq)
	cp := make([]byte, len(frame))
	copy(cp, frame)
	s.blobs[ref] = cp
	return ref, nil
}

// LoadFrameSnapshot fetches a previously offloaded frame by snapshot pointer key.
func (s *InMemoryAppDocSnapshotStore) LoadFrameSnapshot(_ context.Context, _ string, snapshotRef string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	blob, ok := s.blobs[snapshotRef]
	if !ok {
		return nil, fmt.Errorf("app_doc snapshot %q not found", snapshotRef)
	}
	cp := make([]byte, len(blob))
	copy(cp, blob)
	return cp, nil
}
