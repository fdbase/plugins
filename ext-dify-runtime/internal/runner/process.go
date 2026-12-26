// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultStartupTimeout = 30 * time.Second
	defaultShutdownGrace  = 3 * time.Second
	defaultCancelGrace    = 150 * time.Millisecond
	maxNDJSONLineBytes    = 16 << 20 // 16 MiB matching ext/wire v2 frame limit
	maxSessionChunksBytes = 16 << 20 // 16 MiB cumulative chunk cap per session
	maxStderrCaptureBytes = 8 << 10
	maxScrubbedLogBytes   = 2048
)

var (
	reAuthHeaderSecret = regexp.MustCompile(`(?i)\b(authorization\s*[:=]\s*)?(bearer|basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	reKVSecret         = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|refresh[_-]?token|client[_-]?secret|password|passwd|secret|token|x-fdbase-plugin-token|cookie|private[_-]?key)\b(\s*[:=]\s*["']?)([^\s"',;}\]]+)`)
	reKnownPrefixKey   = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{10,}|gh[pousr]_[A-Za-z0-9]{10,}|xox[baprs]-[A-Za-z0-9-]{10,}|AIza[A-Za-z0-9_-]{20,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})\b`)
	reQuerySecret      = regexp.MustCompile(`(?i)([?&](?:token|access_token|api_key|secret|key|sig|signature|ticket|password)=)[^&\s"'<>]+`)
	reURLUserinfo      = regexp.MustCompile(`(?i)(https?://|socks5h?://)([^/\s@]+)@`)
)

// ScrubSecrets redacts bearer tokens, API keys, passwords, URL userinfo, query secrets,
// and any explicit secret values from plugin log messages before emission (capped to 2 KiB).
func ScrubSecrets(msg string, extraSecrets ...string) string {
	out := scrubSecretsUnbounded(msg, extraSecrets...)
	if len(out) > maxScrubbedLogBytes {
		out = out[:maxScrubbedLogBytes] + "..."
	}
	return out
}

func scrubSecretsUnbounded(msg string, extraSecrets ...string) string {
	out := strings.TrimSpace(msg)
	for _, sec := range extraSecrets {
		s := strings.TrimSpace(sec)
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	out = reAuthHeaderSecret.ReplaceAllString(out, "[REDACTED]")
	out = reKVSecret.ReplaceAllString(out, "${1}${2}[REDACTED]")
	out = reKnownPrefixKey.ReplaceAllString(out, "[REDACTED]")
	out = reQuerySecret.ReplaceAllString(out, "${1}[REDACTED]")
	out = reURLUserinfo.ReplaceAllString(out, "${1}[REDACTED]@")
	return out
}

// stderrRingBuffer retains the most recent cap bytes written to Python stderr.
type stderrRingBuffer struct {
	buf  []byte
	cap  int
	pos  int
	full bool
}

func newStderrRingBuffer(capacity int) *stderrRingBuffer {
	if capacity <= 0 {
		capacity = maxStderrCaptureBytes
	}
	return &stderrRingBuffer{
		buf: make([]byte, capacity),
		cap: capacity,
	}
}

func (r *stderrRingBuffer) Write(p []byte) {
	if len(p) == 0 {
		return
	}
	if len(p) >= r.cap {
		copy(r.buf, p[len(p)-r.cap:])
		r.pos = 0
		r.full = true
		return
	}
	first := r.cap - r.pos
	if len(p) <= first {
		copy(r.buf[r.pos:], p)
		r.pos += len(p)
		if r.pos == r.cap {
			r.pos = 0
			r.full = true
		}
		return
	}
	copy(r.buf[r.pos:], p[:first])
	rem := len(p) - first
	copy(r.buf[:rem], p[first:])
	r.pos = rem
	r.full = true
}

func (r *stderrRingBuffer) String() string {
	if !r.full {
		return string(r.buf[:r.pos])
	}
	out := make([]byte, r.cap)
	n := copy(out, r.buf[r.pos:])
	copy(out[n:], r.buf[:r.pos])
	return string(out)
}

var (
	ErrProcessClosed  = errors.New("runner: plugin process closed")
	ErrStartupTimeout = errors.New("runner: plugin process timed out waiting for heartbeat")
)

// PluginRuntimeSpec defines how to launch a specific Dify plugin subprocess.
type PluginRuntimeSpec struct {
	PluginID       string
	WorkDir        string
	PythonBinary   string   // Defaults to "python3" if empty
	Entrypoint     string   // Module passed to -m (e.g. "main") when ScriptArgs is empty
	ScriptArgs     []string // Optional explicit args (e.g. ["main.py"]) overriding -m Entrypoint
	ExtraEnv       map[string]string
	Proxy          ProxyConfig
	StartupTimeout time.Duration
	CancelGrace    time.Duration
	Backcall       BackcallHandler
	Logger         *slog.Logger
}

type activeSession struct {
	meta       BackcallContext
	chunks     []json.RawMessage
	chunkBytes int
	done       chan error
	mu         sync.Mutex
	closed     bool
	backWG     sync.WaitGroup
}

func (s *activeSession) appendChunk(raw json.RawMessage) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	if s.chunkBytes+len(raw) > maxSessionChunksBytes {
		s.mu.Unlock()
		s.finish(fmt.Errorf("runner: session output exceeded %d bytes cap", maxSessionChunksBytes))
		return false
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	s.chunks = append(s.chunks, cp)
	s.chunkBytes += len(cp)
	s.mu.Unlock()
	return true
}

func (s *activeSession) finish(err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	s.done <- err
	close(s.done)
}

func (s *activeSession) snapshotChunks() []json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]json.RawMessage, len(s.chunks))
	copy(out, s.chunks)
	return out
}

// Process manages a single resident Python Dify plugin subprocess speaking full-duplex NDJSON.
type Process struct {
	spec          PluginRuntimeSpec
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	writeMu       sync.Mutex
	sessMu        sync.Mutex
	sessions      map[string]*activeSession
	readyCh       chan struct{}
	readyOnce     sync.Once
	exitedCh      chan struct{}
	exitOnce      sync.Once
	closed        atomic.Bool
	inFlight      atomic.Int32
	lastUsedNanos atomic.Int64
	lastHeartbeat atomic.Int64
	stderrRing    *stderrRingBuffer
	stderrMu      sync.Mutex
	proxySecrets  []string
	logger        *slog.Logger
}

// StartProcess launches the Python plugin subprocess and blocks until it emits its first heartbeat.
func StartProcess(ctx context.Context, spec PluginRuntimeSpec) (*Process, error) {
	if err := ValidateSafeWorkingDir(spec.WorkDir); err != nil {
		return nil, err
	}
	if err := ValidateProxyConfig(spec.Proxy); err != nil {
		return nil, err
	}
	pyBin := strings.TrimSpace(spec.PythonBinary)
	if pyBin == "" {
		pyBin = "python3"
	}
	var args []string
	if len(spec.ScriptArgs) > 0 {
		args = append(args, spec.ScriptArgs...)
	} else {
		entry := strings.TrimSpace(spec.Entrypoint)
		if entry == "" {
			entry = "main"
		}
		if err := ValidateEntrypoint(entry); err != nil {
			return nil, err
		}
		args = []string{"-m", entry}
	}
	if spec.StartupTimeout <= 0 {
		spec.StartupTimeout = defaultStartupTimeout
	}
	if spec.CancelGrace <= 0 {
		spec.CancelGrace = defaultCancelGrace
	}
	logger := spec.Logger
	if logger == nil {
		logger = slog.Default()
	}

	cmd := exec.Command(pyBin, args...)
	cmd.Dir = spec.WorkDir
	cmd.Env = BuildSubprocessEnv(spec.Proxy, spec.ExtraEnv)
	configureProcGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("runner: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("runner: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("runner: stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("runner: start plugin %q: %w", spec.PluginID, err)
	}

	now := time.Now().UnixNano()
	p := &Process{
		spec:         spec,
		cmd:          cmd,
		stdin:        stdin,
		sessions:     make(map[string]*activeSession),
		readyCh:      make(chan struct{}),
		exitedCh:     make(chan struct{}),
		stderrRing:   newStderrRingBuffer(maxStderrCaptureBytes),
		proxySecrets: extractProxySecrets(spec.Proxy),
		logger:       logger,
	}
	p.lastUsedNanos.Store(now)
	p.lastHeartbeat.Store(now)

	go p.readStderr(stderr)
	go p.readStdout(stdout)
	go p.waitExit()

	startCtx, cancel := context.WithTimeout(ctx, spec.StartupTimeout)
	defer cancel()

	select {
	case <-p.readyCh:
		return p, nil
	case <-p.exitedCh:
		return nil, fmt.Errorf("runner: plugin %q exited before heartbeat (stderr: %s)", spec.PluginID, p.stderrSnippet())
	case <-startCtx.Done():
		_ = p.Close()
		return nil, fmt.Errorf("%w: plugin %q (stderr: %s)", ErrStartupTimeout, spec.PluginID, p.stderrSnippet())
	}
}

// Alive reports whether the subprocess is running and not closed.
func (p *Process) Alive() bool {
	if p.closed.Load() {
		return false
	}
	select {
	case <-p.exitedCh:
		return false
	default:
		return true
	}
}

// InFlight returns the number of active concurrent sessions on this subprocess.
func (p *Process) InFlight() int32 {
	return p.inFlight.Load()
}

func (p *Process) reserve() bool {
	if !p.Alive() {
		return false
	}
	p.inFlight.Add(1)
	if !p.Alive() {
		p.inFlight.Add(-1)
		return false
	}
	p.lastUsedNanos.Store(time.Now().UnixNano())
	return true
}

func (p *Process) release() {
	p.lastUsedNanos.Store(time.Now().UnixNano())
	p.inFlight.Add(-1)
}

// LastUsed returns the timestamp of the most recent invocation activity.
func (p *Process) LastUsed() time.Time {
	return time.Unix(0, p.lastUsedNanos.Load())
}

// PID returns the OS process ID of the running subprocess (0 if unavailable).
func (p *Process) PID() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}

// Invoke sends a request frame over stdin and collects streamed stdout chunks until end/error.
func (p *Process) Invoke(ctx context.Context, req InvocationRequest) (*InvocationResult, error) {
	if !p.Alive() {
		return nil, ErrProcessClosed
	}
	if strings.TrimSpace(req.SessionID) == "" {
		return nil, errors.New("runner: session_id is required")
	}

	p.inFlight.Add(1)
	p.lastUsedNanos.Store(time.Now().UnixNano())
	defer func() {
		p.lastUsedNanos.Store(time.Now().UnixNano())
		p.inFlight.Add(-1)
	}()

	sess := &activeSession{
		meta: BackcallContext{
			PluginID:  p.spec.PluginID,
			SessionID: req.SessionID,
			RunToken:  req.RunToken,
			OrgID:     req.OrgID,
			SpaceID:   req.SpaceID,
			UserID:    req.UserID,
		},
		done: make(chan error, 1),
	}

	p.sessMu.Lock()
	if !p.Alive() {
		p.sessMu.Unlock()
		return nil, ErrProcessClosed
	}
	p.sessions[req.SessionID] = sess
	p.sessMu.Unlock()

	defer func() {
		p.sessMu.Lock()
		delete(p.sessions, req.SessionID)
		p.sessMu.Unlock()
		sess.backWG.Wait()
	}()

	payload := buildRequestData(req)
	msg := InStreamMessage{
		SessionID: req.SessionID,
		Context:   map[string]any{},
		Event:     InEventRequest,
		Data:      payload,
	}
	if err := p.writeJSONLine(msg); err != nil {
		return nil, fmt.Errorf("runner: write request frame: %w", err)
	}

	select {
	case err := <-sess.done:
		if err != nil {
			return nil, err
		}
		return &InvocationResult{
			SessionID: req.SessionID,
			Chunks:    sess.snapshotChunks(),
		}, nil
	case <-p.exitedCh:
		return nil, fmt.Errorf("%w: plugin %q terminated during session %s", ErrProcessClosed, p.spec.PluginID, req.SessionID)
	case <-ctx.Done():
		// Best-effort cooperative cancel frame to Python subprocess, followed by
		// hard process-group termination if the Python thread does not stop promptly,
		// preventing orphaned Python threads on timeout or rpc.cancel.
		_ = p.writeJSONLine(InStreamMessage{
			SessionID: req.SessionID,
			Context:   map[string]any{},
			Event:     InEventCancel,
			Data:      map[string]any{"reason": ctx.Err().Error()},
		})
		grace := time.NewTimer(p.spec.CancelGrace)
		select {
		case <-sess.done:
			grace.Stop()
		case <-p.exitedCh:
			grace.Stop()
		case <-grace.C:
			_ = p.Close()
		}
		return nil, ctx.Err()
	}
}

// Close gracefully terminates the subprocess group (SIGTERM -> grace -> SIGKILL).
func (p *Process) Close() error {
	if !p.closed.CompareAndSwap(false, true) {
		<-p.exitedCh
		return nil
	}
	p.writeMu.Lock()
	_ = p.stdin.Close()
	p.writeMu.Unlock()

	signalProcessGroup(p.cmd, syscall.SIGTERM)

	timer := time.NewTimer(defaultShutdownGrace)
	defer timer.Stop()
	select {
	case <-p.exitedCh:
	case <-timer.C:
		signalProcessGroup(p.cmd, syscall.SIGKILL)
		<-p.exitedCh
	}
	return nil
}

func (p *Process) writeJSONLine(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.closed.Load() {
		return ErrProcessClosed
	}
	_, err = p.stdin.Write(raw)
	return err
}

func (p *Process) readStdout(r io.Reader) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := readBoundedLine(br, maxNDJSONLineBytes)
		if len(line) > 0 {
			p.handleStdoutLine(line)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !p.closed.Load() {
				p.logger.Warn("dify plugin stdout read error; terminating subprocess", "plugin_id", p.spec.PluginID, "error", err)
				p.failSession("", fmt.Errorf("runner: stdout protocol error: %w", err))
				go func() { _ = p.Close() }()
			}
			return
		}
	}
}

func readBoundedLine(br *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		frag, isPrefix, err := br.ReadLine()
		if len(frag) > 0 {
			if len(buf)+len(frag) > limit {
				return nil, fmt.Errorf("ndjson line exceeds %d bytes", limit)
			}
			buf = append(buf, frag...)
		}
		if !isPrefix || err != nil {
			return buf, err
		}
	}
}

func (p *Process) handleStdoutLine(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return
	}
	var ev UniversalEvent
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		p.logger.Debug("ignoring non-JSON plugin stdout line", "plugin_id", p.spec.PluginID)
		return
	}

	switch ev.Event {
	case OutEventHeartbeat:
		p.lastHeartbeat.Store(time.Now().UnixNano())
		p.readyOnce.Do(func() { close(p.readyCh) })
	case OutEventLog:
		var lp LogPayload
		if json.Unmarshal(ev.Data, &lp) == nil {
			p.logger.Info("dify plugin log",
				"plugin_id", p.spec.PluginID,
				"level", lp.Level,
				"message", ScrubSecrets(lp.Message, p.proxySecrets...),
			)
		}
	case OutEventError:
		p.failSession(ev.SessionID, fmt.Errorf("plugin process error: %s", string(ev.Data)))
	case OutEventSession:
		p.handleSessionEvent(ev.SessionID, ev.Data)
	}
}

func (p *Process) handleSessionEvent(sessionID string, raw json.RawMessage) {
	var sm SessionMessage
	if err := json.Unmarshal(raw, &sm); err != nil {
		p.failSession(sessionID, fmt.Errorf("invalid session message: %w", err))
		return
	}

	p.sessMu.Lock()
	sess, ok := p.sessions[sessionID]
	p.sessMu.Unlock()
	if !ok {
		return
	}

	switch sm.Type {
	case SessionMsgStream:
		sess.appendChunk(sm.Data)
	case SessionMsgEnd:
		sess.finish(nil)
	case SessionMsgError:
		var ep ErrorPayload
		if err := json.Unmarshal(sm.Data, &ep); err == nil && ep.Message != "" {
			sess.finish(ep)
		} else {
			sess.finish(fmt.Errorf("plugin error: %s", string(sm.Data)))
		}
	case SessionMsgInvoke:
		var inv BackwardsInvokePayload
		if err := json.Unmarshal(sm.Data, &inv); err != nil {
			resp := &processResponder{proc: p, sessionID: sessionID, reqID: ""}
			_ = resp.WriteError(fmt.Errorf("invalid backwards invoke payload: %w", err))
			_ = resp.End()
			return
		}
		resp := &processResponder{proc: p, sessionID: sessionID, reqID: inv.BackwardsRequestID}
		if p.spec.Backcall == nil {
			_ = resp.WriteError(errors.New("backwards invocation handler not configured"))
			_ = resp.End()
			return
		}
		sess.backWG.Add(1)
		go func() {
			defer sess.backWG.Done()
			p.spec.Backcall.HandleBackcall(sess.meta, inv, resp)
		}()
	}
}

func (p *Process) failSession(sessionID string, err error) {
	p.sessMu.Lock()
	if sessionID != "" {
		if s, ok := p.sessions[sessionID]; ok {
			p.sessMu.Unlock()
			s.finish(err)
			return
		}
	}
	all := make([]*activeSession, 0, len(p.sessions))
	for _, s := range p.sessions {
		all = append(all, s)
	}
	p.sessMu.Unlock()
	for _, s := range all {
		s.finish(err)
	}
}

func (p *Process) readStderr(r io.Reader) {
	buf := make([]byte, 2048)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			p.stderrMu.Lock()
			p.stderrRing.Write(buf[:n])
			p.stderrMu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// StderrTail returns the most recent bounded tail of subprocess stderr with secrets scrubbed.
func (p *Process) StderrTail() string {
	return p.stderrSnippet()
}

func (p *Process) stderrSnippet() string {
	p.stderrMu.Lock()
	raw := p.stderrRing.String()
	p.stderrMu.Unlock()
	return scrubSecretsUnbounded(raw, p.proxySecrets...)
}

func extractProxySecrets(cfg ProxyConfig) []string {
	var out []string
	for _, raw := range []string{cfg.HTTPProxy, cfg.HTTPSProxy} {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.User == nil {
			continue
		}
		if pw, ok := u.User.Password(); ok && len(pw) >= 4 {
			out = append(out, pw)
		}
	}
	return out
}

func (p *Process) waitExit() {
	_ = p.cmd.Wait()
	p.exitOnce.Do(func() { close(p.exitedCh) })
	p.failSession("", fmt.Errorf("%w: plugin %q exited", ErrProcessClosed, p.spec.PluginID))
}

type processResponder struct {
	proc      *Process
	sessionID string
	reqID     string
}

func (r *processResponder) WriteResponse(message string, data any) error {
	return r.proc.writeJSONLine(InStreamMessage{
		SessionID: r.sessionID,
		Context:   map[string]any{},
		Event:     InEventBackwardsResponse,
		Data: BackwardsResponseEvent{
			BackwardsRequestID: r.reqID,
			Event:              BackwardsEventResponse,
			Message:            message,
			Data:               data,
		},
	})
}

func (r *processResponder) WriteError(err error) error {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	return r.proc.writeJSONLine(InStreamMessage{
		SessionID: r.sessionID,
		Context:   map[string]any{},
		Event:     InEventBackwardsResponse,
		Data: BackwardsResponseEvent{
			BackwardsRequestID: r.reqID,
			Event:              BackwardsEventError,
			Message:            msg,
		},
	})
}

func (r *processResponder) End() error {
	return r.proc.writeJSONLine(InStreamMessage{
		SessionID: r.sessionID,
		Context:   map[string]any{},
		Event:     InEventBackwardsResponse,
		Data: BackwardsResponseEvent{
			BackwardsRequestID: r.reqID,
			Event:              BackwardsEventEnd,
		},
	})
}

func buildRequestData(req InvocationRequest) map[string]any {
	data := make(map[string]any, 8+len(req.ExtraData))
	for k, v := range req.ExtraData {
		data[k] = v
	}
	if req.AccessType != "" {
		data["type"] = req.AccessType
	}
	if req.Action != "" {
		data["action"] = req.Action
	}
	if req.UserID != "" {
		data["user_id"] = req.UserID
	}
	if req.Provider != "" {
		data["provider"] = req.Provider
	}
	if req.Tool != "" {
		data["tool"] = req.Tool
	}
	if req.Credentials != nil {
		data["credentials"] = req.Credentials
	}
	if req.Parameters != nil {
		data["tool_parameters"] = req.Parameters
	}
	return data
}
