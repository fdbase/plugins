// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package wirebridge

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// PeerSession manages a single full-duplex JSON-RPC 2.0 connection over Reverse WS or UDS,
// multiplexing inbound Host -> Plugin RPC requests and outbound Plugin -> Host CallHost calls.
type PeerSession struct {
	bridge    *Bridge
	writeFn   func(ctx context.Context, raw []byte) error
	readFn    func(ctx context.Context) ([]byte, error)
	closeFn   func() error
	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[uint64]chan Frame
	nextID    atomic.Uint64
	doneCh    chan struct{}
	doneOnce  sync.Once
}

func newPeerSession(
	bridge *Bridge,
	readFn func(ctx context.Context) ([]byte, error),
	writeFn func(ctx context.Context, raw []byte) error,
	closeFn func() error,
) *PeerSession {
	return &PeerSession{
		bridge:  bridge,
		readFn:  readFn,
		writeFn: writeFn,
		closeFn: closeFn,
		pending: make(map[uint64]chan Frame),
		doneCh:  make(chan struct{}),
	}
}

// CallHost sends an outbound JSON-RPC 2.0 request to the FDBase host and awaits its response.
func (s *PeerSession) CallHost(ctx context.Context, method string, params any, result any) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("wirebridge: marshal %s params: %w", method, err)
	}
	id := s.nextID.Add(1)
	respCh := make(chan Frame, 1)

	s.pendingMu.Lock()
	select {
	case <-s.doneCh:
		s.pendingMu.Unlock()
		return errors.New("wirebridge: peer session closed")
	default:
		s.pending[id] = respCh
	}
	s.pendingMu.Unlock()

	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, id)
		s.pendingMu.Unlock()
	}()

	frame := Frame{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Method:  method,
		Params:  rawParams,
	}
	if err := s.sendFrame(ctx, frame); err != nil {
		return err
	}

	select {
	case resp := <-respCh:
		if resp.Error != nil {
			return resp.Error
		}
		if result != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, result); err != nil {
				return fmt.Errorf("wirebridge: decode %s result: %w", method, err)
			}
		}
		return nil
	case <-s.doneCh:
		return errors.New("wirebridge: peer session closed while awaiting response")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *PeerSession) sendFrame(ctx context.Context, f Frame) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(raw) > DefaultMaxFrameSize {
		return fmt.Errorf("wirebridge: outbound frame size %d exceeds %d bytes", len(raw), DefaultMaxFrameSize)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.writeFn(ctx, raw)
}

func (s *PeerSession) serveLoop(ctx context.Context) error {
	defer func() {
		s.doneOnce.Do(func() { close(s.doneCh) })
		if s.closeFn != nil {
			_ = s.closeFn()
		}
	}()

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		raw, err := s.readFn(ctx)
		if err != nil {
			return err
		}
		if len(raw) > DefaultMaxFrameSize {
			continue
		}
		var frame Frame
		if err := json.Unmarshal(raw, &frame); err != nil {
			continue
		}

		// Response to an outbound CallHost request.
		if frame.Method == "" && frame.ID != 0 {
			s.pendingMu.Lock()
			ch, ok := s.pending[frame.ID]
			if ok {
				delete(s.pending, frame.ID)
			}
			s.pendingMu.Unlock()
			if ok {
				ch <- frame
			}
			continue
		}

		// Inbound Host -> Plugin request.
		if frame.Method != "" {
			wg.Add(1)
			go func(req Frame) {
				defer wg.Done()
				res, rpcErr := s.bridge.Dispatch(ctx, req.Method, req.Params)
				if req.ID == 0 {
					return
				}
				respFrame := Frame{
					JSONRPC: JSONRPCVersion,
					ID:      req.ID,
					Result:  res,
					Error:   rpcErr,
				}
				_ = s.sendFrame(ctx, respFrame)
			}(frame)
		}
	}
}

// RunReverseWS connects to the FDBase host over Reverse WebSocket, registers, and serves RPCs.
func (b *Bridge) RunReverseWS(ctx context.Context, endpoint, token string) error {
	opts := &websocket.DialOptions{}
	if strings.TrimSpace(token) != "" {
		opts.HTTPHeader = http.Header{
			HeaderPluginToken: []string{token},
		}
	}
	conn, _, err := websocket.Dial(ctx, endpoint, opts)
	if err != nil {
		return fmt.Errorf("wirebridge: dial reverse ws %q: %w", endpoint, err)
	}
	conn.SetReadLimit(DefaultMaxFrameSize)

	sess := newPeerSession(
		b,
		func(rctx context.Context) ([]byte, error) {
			_, data, err := conn.Read(rctx)
			return data, err
		},
		func(wctx context.Context, raw []byte) error {
			return conn.Write(wctx, websocket.MessageText, raw)
		},
		func() error {
			return conn.Close(websocket.StatusNormalClosure, "shutdown")
		},
	)
	b.SetHostCaller(sess)
	defer b.SetHostCaller(nil)

	loopErrCh := make(chan error, 1)
	go func() {
		loopErrCh <- sess.serveLoop(ctx)
	}()

	var regRes RegisterResult
	regCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = sess.CallHost(regCtx, MethodPluginRegister, b.RegisterPayload(), &regRes)
	cancel()
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, "register failed")
		return fmt.Errorf("wirebridge: plugin.register failed: %w", err)
	}

	select {
	case err := <-loopErrCh:
		return err
	case <-ctx.Done():
		_ = conn.Close(websocket.StatusNormalClosure, "context canceled")
		<-loopErrCh
		return ctx.Err()
	}
}

// ServeUDSConn runs a full-duplex length-prefixed (4-byte big-endian) JSON-RPC 2.0 session
// over an accepted or dialed Unix Domain Socket connection.
func (b *Bridge) ServeUDSConn(ctx context.Context, conn net.Conn, initiateHandshake bool) error {
	sess := newPeerSession(
		b,
		func(rctx context.Context) ([]byte, error) {
			return readLengthPrefixedFrame(rctx, conn)
		},
		func(wctx context.Context, raw []byte) error {
			return writeLengthPrefixedFrame(wctx, conn, raw)
		},
		conn.Close,
	)
	b.SetHostCaller(sess)
	defer b.SetHostCaller(nil)

	loopErrCh := make(chan error, 1)
	go func() {
		loopErrCh <- sess.serveLoop(ctx)
	}()

	if initiateHandshake {
		var regRes RegisterResult
		regCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := sess.CallHost(regCtx, MethodPluginRegister, b.RegisterPayload(), &regRes)
		cancel()
		if err != nil {
			_ = conn.Close()
			<-loopErrCh
			return fmt.Errorf("wirebridge: uds plugin.register failed: %w", err)
		}
	}

	select {
	case err := <-loopErrCh:
		return err
	case <-ctx.Done():
		_ = conn.Close()
		<-loopErrCh
		return ctx.Err()
	}
}

// DialUDS connects to a host Unix Domain Socket and runs the wire v2 session.
func (b *Bridge) DialUDS(ctx context.Context, socketPath string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return fmt.Errorf("wirebridge: dial uds %q: %w", socketPath, err)
	}
	return b.ServeUDSConn(ctx, conn, true)
}

func (b *Bridge) isHTTPTransport() bool {
	switch strings.ToLower(strings.TrimSpace(b.cfg.Transport)) {
	case "streamable_http", "http":
		return true
	default:
		return false
	}
}

func extractRequestPluginToken(r *http.Request) string {
	if tok := strings.TrimSpace(r.Header.Get(HeaderPluginToken)); tok != "" {
		return tok
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

// HTTPHandler returns an http.Handler serving /healthz and, strictly in
// streamable_http/http transport mode, an authenticated POST /rpc (JSON-RPC 2.0) endpoint.
func (b *Bridge) HTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		res, _ := b.handleHealth()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(res)
	})
	if b.isHTTPTransport() {
		mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			expectedTok := strings.TrimSpace(b.cfg.Token)
			if expectedTok == "" {
				http.Error(w, "wire auth token not configured", http.StatusServiceUnavailable)
				return
			}
			gotTok := extractRequestPluginToken(r)
			if gotTok == "" || subtle.ConstantTimeCompare([]byte(gotTok), []byte(expectedTok)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			raw, err := io.ReadAll(io.LimitReader(r.Body, DefaultMaxFrameSize+1))
			if err != nil || len(raw) > DefaultMaxFrameSize {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			var req Frame
			if err := json.Unmarshal(raw, &req); err != nil {
				writeHTTPJSONFrame(w, Frame{
					JSONRPC: JSONRPCVersion,
					Error:   &RPCError{Code: CodeParseError, Message: "invalid JSON-RPC payload"},
				})
				return
			}
			res, rpcErr := b.Dispatch(r.Context(), req.Method, req.Params)
			writeHTTPJSONFrame(w, Frame{
				JSONRPC: JSONRPCVersion,
				ID:      req.ID,
				Result:  res,
				Error:   rpcErr,
			})
		})
	}
	return mux
}

func writeHTTPJSONFrame(w http.ResponseWriter, f Frame) {
	w.Header().Set("Content-Type", "application/json")
	b, _ := json.Marshal(f)
	_, _ = w.Write(b)
}

func readLengthPrefixedFrame(ctx context.Context, conn net.Conn) ([]byte, error) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
		defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	}
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(hdr[:])
	if size == 0 || size > DefaultMaxFrameSize {
		return nil, fmt.Errorf("wirebridge: invalid uds frame length %d", size)
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeLengthPrefixedFrame(ctx context.Context, conn net.Conn, raw []byte) error {
	if len(raw) > DefaultMaxFrameSize {
		return fmt.Errorf("wirebridge: uds frame too large (%d bytes)", len(raw))
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetWriteDeadline(deadline)
		defer func() { _ = conn.SetWriteDeadline(time.Time{}) }()
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
	if _, err := conn.Write(hdr[:]); err != nil {
		return err
	}
	_, err := conn.Write(raw)
	return err
}
