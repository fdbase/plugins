package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	defaultPingInterval       = 25 * time.Second
	defaultWriteTimeout       = 5 * time.Second
	defaultRPCTimeout         = 15 * time.Second
	defaultInitialBackoff     = 500 * time.Millisecond
	defaultMaxBackoff         = 30 * time.Second
	defaultReadLimitBytes     = 16 << 20 // 16 MiB (aligned with server wire.DefaultMaxFrameBytes)
	defaultWebhookMaxBody     = 4 << 20  // 4 MiB max inbound webhook HTTP body
	defaultUDSReadTimeout     = 10 * time.Second
	defaultUDSInlineThreshold = 128 * 1024
	defaultSendQueueSize      = 128
	defaultMaxConcurrentReqs  = 64
	defaultDedupMaxEntries    = 4096
	defaultDedupTTL           = DefaultReplayWindow * 2

	// Terminal close codes signaling the plugin to stop reconnecting.
	wsCloseAuthRevoked  websocket.StatusCode = 4401
	wsClosePluginBanned websocket.StatusCode = 4403
)

// ErrNotConnected is returned when channel.inbound is called while Reverse WS is offline.
var ErrNotConnected = errors.New("reverse websocket session is not connected")

// RuntimeConfig configures the channel plugin runtime (Reverse WS or UDS, wire v2 or legacy).
type RuntimeConfig struct {
	ServerURL      string
	UDSSocket      string // Optional Unix Domain Socket path for local ext/wire v2 transport.
	Protocol       string // "" or "auto" (default), "wire_v2" (fdbase.wire/v2), "legacy" (channel.*)
	Token          string
	AuthMode       string // "" or "both" (default), "header" (X-FDBase-Plugin-Token), "bearer" (Authorization: Bearer)
	Adapter        string
	Slug           string
	WebhookListen         string
	WebhookSecret         string
	AllowInsecureWebhooks bool  // Explicit dev opt-in to accept webhooks when neither Mode B nor adapter secret is configured.
	MaxWebhookBodyBytes   int64 // Optional override for max inbound webhook HTTP body bytes (defaults to 4 MiB).
	AdapterConfigs        map[string]map[string]any
	DryRun         bool
	PingInterval   time.Duration
	WriteTimeout   time.Duration
	RPCTimeout     time.Duration
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	HTTPClient     *http.Client
	Logger         *slog.Logger
}

type inFlightEntry struct {
	seq    uint64
	cancel context.CancelFunc
}

type wsSession struct {
	conn      *websocket.Conn
	rawConn   net.Conn
	udsConn   net.Conn
	udsReader *bufio.Reader
	udsWriter *bufio.Writer
	sendCh    chan RPCFrame
	reqSem    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
	reqSeq    atomic.Int64

	pendingMu   sync.Mutex
	pending     map[string]chan RPCFrame
	inFlightMu  sync.Mutex
	inFlight    map[string]inFlightEntry
	inFlightSeq uint64
}

func newWSSession(conn *websocket.Conn, rawConn net.Conn) *wsSession {
	return &wsSession{
		conn:     conn,
		rawConn:  rawConn,
		sendCh:   make(chan RPCFrame, defaultSendQueueSize),
		reqSem:   make(chan struct{}, defaultMaxConcurrentReqs),
		doneCh:   make(chan struct{}),
		pending:  make(map[string]chan RPCFrame),
		inFlight: make(map[string]inFlightEntry),
	}
}

func newUDSSession(conn net.Conn) *wsSession {
	return &wsSession{
		udsConn:   conn,
		udsReader: bufio.NewReaderSize(conn, 64*1024),
		udsWriter: bufio.NewWriterSize(conn, 64*1024),
		sendCh:    make(chan RPCFrame, defaultSendQueueSize),
		reqSem:    make(chan struct{}, defaultMaxConcurrentReqs),
		doneCh:    make(chan struct{}),
		pending:   make(map[string]chan RPCFrame),
		inFlight:  make(map[string]inFlightEntry),
	}
}

func (s *wsSession) readFrame(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.udsConn != nil {
		defer func() { _ = s.udsConn.SetReadDeadline(time.Time{}) }()
		if dl, ok := ctx.Deadline(); ok {
			_ = s.udsConn.SetReadDeadline(dl)
		} else {
			_ = s.udsConn.SetReadDeadline(time.Time{})
		}
		if ctx.Done() != nil {
			stopCancel := context.AfterFunc(ctx, func() {
				_ = s.udsConn.SetReadDeadline(time.Now())
			})
			defer stopCancel()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}

		var hdr [4]byte
		if _, err := io.ReadFull(s.udsReader, hdr[:]); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		size := binary.BigEndian.Uint32(hdr[:])
		if size == 0 || size > defaultReadLimitBytes {
			return nil, fmt.Errorf("invalid uds frame size %d", size)
		}

		bodyDeadline := time.Now().Add(defaultUDSReadTimeout)
		if dl, ok := ctx.Deadline(); ok && dl.Before(bodyDeadline) {
			bodyDeadline = dl
		}
		_ = s.udsConn.SetReadDeadline(bodyDeadline)
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if size <= defaultUDSInlineThreshold {
			buf := make([]byte, size)
			if _, err := io.ReadFull(s.udsReader, buf); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, err
			}
			return buf, nil
		}
		var buf bytes.Buffer
		buf.Grow(defaultUDSInlineThreshold)
		if _, err := io.CopyN(&buf, s.udsReader, int64(size)); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		return buf.Bytes(), nil
	}
	for {
		msgType, data, err := s.conn.Read(ctx)
		if err != nil {
			return nil, err
		}
		if msgType != websocket.MessageText && msgType != websocket.MessageBinary {
			continue
		}
		return data, nil
	}
}

func (s *wsSession) writeFrame(ctx context.Context, raw []byte) error {
	if s.udsConn != nil {
		if deadline, ok := ctx.Deadline(); ok {
			_ = s.udsConn.SetWriteDeadline(deadline)
		} else {
			_ = s.udsConn.SetWriteDeadline(time.Time{})
		}
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
		if _, err := s.udsWriter.Write(hdr[:]); err != nil {
			return err
		}
		if _, err := s.udsWriter.Write(raw); err != nil {
			return err
		}
		return s.udsWriter.Flush()
	}
	return s.conn.Write(ctx, websocket.MessageText, raw)
}

func (s *wsSession) close(code websocket.StatusCode, reason string) {
	s.closeOnce.Do(func() {
		close(s.doneCh)

		s.inFlightMu.Lock()
		for k, entry := range s.inFlight {
			if entry.cancel != nil {
				entry.cancel()
			}
			delete(s.inFlight, k)
		}
		s.inFlightMu.Unlock()

		s.pendingMu.Lock()
		for k, ch := range s.pending {
			close(ch)
			delete(s.pending, k)
		}
		s.pendingMu.Unlock()

		if s.udsConn != nil {
			_ = s.udsConn.Close()
			return
		}

		// Bound the RFC 6455 close handshake via the underlying net.Conn deadline so
		// coder/websocket's internal 5s waitCloseHandshake() can never stall shutdown,
		// then guarantee immediate teardown with CloseNow().
		if s.rawConn != nil {
			_ = s.rawConn.SetDeadline(time.Now().Add(150 * time.Millisecond))
			_ = s.conn.Close(code, reason)
			_ = s.conn.CloseNow()
		} else if s.conn != nil {
			_ = s.conn.CloseNow()
		}
	})
}

func (s *wsSession) enqueue(ctx context.Context, frame RPCFrame) error {
	select {
	case <-s.doneCh:
		return ErrNotConnected
	default:
	}
	select {
	case s.sendCh <- frame:
		return nil
	case <-s.doneCh:
		return ErrNotConnected
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *wsSession) tryEnqueue(frame RPCFrame) bool {
	select {
	case <-s.doneCh:
		return false
	default:
	}
	select {
	case s.sendCh <- frame:
		return true
	default:
		return false
	}
}

func canonicalRPCID(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return "s:" + s
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return "i:" + strconv.FormatInt(n, 10)
	}
	return "r:" + trimmed
}

func (s *wsSession) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	idNum := s.reqSeq.Add(1)
	idRaw := json.RawMessage(strconv.FormatInt(idNum, 10))
	key := "i:" + strconv.FormatInt(idNum, 10)

	var paramsRaw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("marshal params for %s: %w", method, err)
		}
		paramsRaw = b
	}

	respCh := make(chan RPCFrame, 1)
	s.pendingMu.Lock()
	select {
	case <-s.doneCh:
		s.pendingMu.Unlock()
		return nil, ErrNotConnected
	default:
		s.pending[key] = respCh
	}
	s.pendingMu.Unlock()

	if err := s.enqueue(ctx, RPCFrame{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	}); err != nil {
		s.pendingMu.Lock()
		delete(s.pending, key)
		s.pendingMu.Unlock()
		return nil, err
	}

	select {
	case resp, ok := <-respCh:
		if !ok {
			return nil, ErrNotConnected
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-s.doneCh:
		return nil, ErrNotConnected
	case <-ctx.Done():
		s.pendingMu.Lock()
		delete(s.pending, key)
		s.pendingMu.Unlock()
		return nil, ctx.Err()
	}
}

// PluginRuntime manages the out-of-process Reverse WebSocket connection, JSON-RPC 2.0
// multiplexing, automatic exponential-backoff reconnection, heartbeat pings, and optional
// external IM webhook ingress HTTP server.
type PluginRuntime struct {
	cfg          RuntimeConfig
	slug         string
	wsEndpoint   string
	udsSocket    string
	useWireV2    bool
	adapters     map[string]ProviderAdapter
	adapterOrder []string
	adapterCaps  map[string][]string
	capabilities []string
	httpClient   *http.Client
	logger       *slog.Logger
	startedAt    time.Time
	pingCount    atomic.Int64

	sessMu  sync.RWMutex
	session *wsSession

	webhookMu   sync.Mutex
	webhookAddr string
	webhookSrv  *http.Server

	dedupMu    sync.Mutex
	dedupSeen  map[string]time.Time
	dedupOrder []string

	readyMu sync.Mutex
	readyCh chan struct{}
}

// NewPluginRuntime validates cfg and initializes the requested official IM adapter(s).
func NewPluginRuntime(cfg RuntimeConfig) (*PluginRuntime, error) {
	udsSocket := strings.TrimSpace(cfg.UDSSocket)
	if udsSocket == "" && strings.TrimSpace(cfg.ServerURL) == "" {
		return nil, errors.New("--server-url (or FDBASE_SERVER_URL) or --uds-socket is required")
	}
	adapterSpec := normalizeAdapterKey(cfg.Adapter)
	if adapterSpec == "" {
		return nil, errors.New("--adapter (or FDBASE_PLUGIN_ADAPTER) is required")
	}

	var keys []string
	if adapterSpec == "all" {
		keys = append(keys, allAdapterKeys...)
	} else {
		keys = []string{adapterSpec}
	}

	adapters := make(map[string]ProviderAdapter, len(keys))
	adapterCaps := make(map[string][]string, len(keys))
	capSet := make(map[string]bool)
	for _, key := range keys {
		adp, err := newProviderAdapter(key)
		if err != nil {
			return nil, err
		}
		adpCfg := make(map[string]any)
		if cfg.AdapterConfigs != nil {
			for k, v := range cfg.AdapterConfigs[key] {
				adpCfg[k] = v
			}
			for k, v := range cfg.AdapterConfigs[adp.Driver()] {
				adpCfg[k] = v
			}
			for k, v := range cfg.AdapterConfigs[adp.Slug()] {
				adpCfg[k] = v
			}
		}
		if cfg.DryRun {
			adpCfg["dry_run"] = true
		}
		if err := adp.Init(adpCfg); err != nil {
			return nil, fmt.Errorf("init adapter %q: %w", key, err)
		}
		adapters[adp.AdapterKey()] = adp
		adpCaps := append([]string(nil), adp.Capabilities()...)
		adapterCaps[adp.AdapterKey()] = adpCaps
		for _, c := range adpCaps {
			capSet[c] = true
		}
	}

	slug := strings.TrimSpace(cfg.Slug)
	if slug == "" {
		if len(keys) == 1 {
			slug = adapters[keys[0]].Slug()
		} else {
			slug = "channel-all"
		}
	}

	protoMode := strings.ToLower(strings.TrimSpace(cfg.Protocol))
	useWireV2 := protoMode == "wire_v2" || protoMode == "v2" || udsSocket != "" ||
		strings.Contains(strings.ToLower(cfg.ServerURL), "/api/v1/ext/wire/ws")

	var wsEndpoint string
	if udsSocket == "" {
		var err error
		wsEndpoint, err = buildWSEndpointForMode(cfg.ServerURL, slug, useWireV2)
		if err != nil {
			return nil, err
		}
	}

	caps := make([]string, 0, len(capSet))
	for c := range capSet {
		caps = append(caps, c)
	}
	sort.Strings(caps)

	if cfg.PingInterval <= 0 {
		cfg.PingInterval = defaultPingInterval
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultWriteTimeout
	}
	if cfg.RPCTimeout <= 0 {
		cfg.RPCTimeout = defaultRPCTimeout
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultMaxBackoff
	}
	httpClient := ensureSafeHTTPClient(cfg.HTTPClient)
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return &PluginRuntime{
		cfg:          cfg,
		slug:         slug,
		wsEndpoint:   wsEndpoint,
		udsSocket:    udsSocket,
		useWireV2:    useWireV2,
		adapters:     adapters,
		adapterOrder: keys,
		adapterCaps:  adapterCaps,
		capabilities: caps,
		httpClient:   httpClient,
		logger:       logger,
		startedAt:    time.Now().UTC(),
		dedupSeen:    make(map[string]time.Time),
		readyCh:      make(chan struct{}),
	}, nil
}

func buildWSEndpoint(serverURL, slug string) (string, error) {
	return buildWSEndpointForMode(serverURL, slug, false)
}

func buildWSEndpointForMode(serverURL, slug string, wireV2 bool) (string, error) {
	raw := strings.TrimSpace(serverURL)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid server URL %q", serverURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported server URL scheme %q", u.Scheme)
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(cleanPath, "/ws") {
		if wireV2 {
			u.Path = cleanPath + "/api/v1/ext/wire/ws"
			q := u.Query()
			if q.Get("slug") == "" {
				q.Set("slug", slug)
			}
			u.RawQuery = q.Encode()
		} else {
			u.Path = cleanPath + "/api/v1/ext/channels/" + url.PathEscape(slug) + "/ws"
		}
	}
	return u.String(), nil
}

// Slug returns the plugin slug registered on the control plane.
func (r *PluginRuntime) Slug() string { return r.slug }

// ManifestV2 builds the canonical fdbase.ext/v2 manifest sent in `plugin.register`
// so live Cordis-bound wire v2 Hubs accept and mount this channel plugin cleanly.
func (r *PluginRuntime) ManifestV2(transportName string) *extsdk.ManifestV2 {
	tr := extsdk.TransportReverseWS
	ep := r.wsEndpoint
	if transportName == string(extsdk.TransportUnixSocket) || r.udsSocket != "" {
		tr = extsdk.TransportUnixSocket
		ep = strings.TrimSpace(r.udsSocket)
		if ep != "" && !strings.HasPrefix(ep, "unix://") {
			ep = "unix://" + ep
		}
	}
	ver := strings.TrimSpace(Version)
	if ver == "" {
		ver = "0.8.2"
	}
	provides := []string{"ext.channel." + r.slug}
	for _, adp := range r.adapterOrder {
		tok := "ext.channel.adapter." + adp
		if tok != provides[0] {
			provides = append(provides, tok)
		}
	}
	m := &extsdk.ManifestV2{
		SchemaVersion: extsdk.SchemaVersionV2,
		ID:            "fdbase." + r.slug,
		Slug:          r.slug,
		Version:       ver,
		Name: map[string]string{
			"en":    "FDBase Channel Plugin (" + r.slug + ")",
			"zh-CN": "FDBase 渠道插件 (" + r.slug + ")",
		},
		License: "Apache-2.0",
		Runtime: extsdk.RuntimeSpec{
			Tier:        extsdk.TierSidecar,
			Transport:   tr,
			Endpoint:    ep,
			Healthcheck: "/healthz",
		},
		Provides: provides,
		Permissions: extsdk.Permissions{
			RequiredRole: extsdk.RoleMember,
		},
	}
	if m.Validate() != nil {
		// Ensure non-semver dev build strings (e.g. "dev") never break runtime mounting.
		m.Version = "0.8.2"
	}
	return m
}

// WSEndpoint returns the resolved Reverse WebSocket URL.
func (r *PluginRuntime) WSEndpoint() string { return r.wsEndpoint }

// WebhookAddr returns the actual bound HTTP address when --webhook-listen is enabled.
func (r *PluginRuntime) WebhookAddr() string {
	r.webhookMu.Lock()
	defer r.webhookMu.Unlock()
	return r.webhookAddr
}

// Health returns a point-in-time HealthResult snapshot.
func (r *PluginRuntime) Health() HealthResult {
	r.sessMu.RLock()
	connected := r.session != nil
	r.sessMu.RUnlock()
	return HealthResult{
		OK:        true,
		Slug:      r.slug,
		Version:   Version,
		Adapters:  append([]string(nil), r.adapterOrder...),
		Connected: connected,
		UptimeMS:  time.Since(r.startedAt).Milliseconds(),
		PingCount: r.pingCount.Load(),
	}
}

// WaitConnected blocks until the plugin completes channel.register on an active session or ctx expires.
func (r *PluginRuntime) WaitConnected(ctx context.Context) error {
	for {
		r.sessMu.RLock()
		connected := r.session != nil
		r.sessMu.RUnlock()
		if connected {
			return nil
		}
		r.readyMu.Lock()
		ch := r.readyCh
		r.readyMu.Unlock()
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Run starts the optional webhook HTTP server, any adapter-native background ingress
// (e.g. Slack Socket Mode when app_token is configured), and maintains the Reverse WS session
// with exponential-backoff reconnection until ctx is cancelled or the server closes with a terminal code.
func (r *PluginRuntime) Run(ctx context.Context) error {
	if strings.TrimSpace(r.cfg.WebhookListen) != "" {
		if err := r.startWebhookServer(r.cfg.WebhookListen); err != nil {
			return fmt.Errorf("start webhook server: %w", err)
		}
		defer r.stopWebhookServer()
	}

	ingressCtx, ingressCancel := context.WithCancel(ctx)
	var ingressWG sync.WaitGroup
	defer func() {
		ingressCancel()
		ingressWG.Wait()
	}()
	for _, key := range r.adapterOrder {
		adp := r.adapters[key]
		runner, ok := adp.(BackgroundIngressRunner)
		if !ok || !runner.HasBackgroundIngress() {
			continue
		}
		adpKey := key
		ingressWG.Add(1)
		go func() {
			defer ingressWG.Done()
			if err := runner.RunIngress(ingressCtx, r.httpClient, r.emitBackgroundInbound, r.logger); err != nil && ingressCtx.Err() == nil {
				r.logger.Warn("adapter background ingress exited", "adapter", adpKey, "err", err)
			}
		}()
	}

	backoff := r.cfg.InitialBackoff
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		registered, terminal, err := r.runSession(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if terminal {
			return err
		}
		if registered {
			backoff = r.cfg.InitialBackoff
		}
		if err != nil {
			r.logger.Warn("reverse ws session ended; scheduling reconnect",
				"slug", r.slug, "backoff", backoff.String(), "err", err)
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}

		backoff *= 2
		if backoff > r.cfg.MaxBackoff {
			backoff = r.cfg.MaxBackoff
		}
	}
}

func (r *PluginRuntime) runSession(ctx context.Context) (registered bool, terminal bool, err error) {
	var (
		sess          *wsSession
		transportName = string(extsdk.TransportReverseWS)
	)

	if r.udsSocket != "" {
		transportName = string(extsdk.TransportUnixSocket)
		dialCtx, dialCancel := context.WithTimeout(ctx, r.cfg.RPCTimeout)
		var d net.Dialer
		uconn, uErr := d.DialContext(dialCtx, "unix", r.udsSocket)
		dialCancel()
		if uErr != nil {
			return false, false, fmt.Errorf("dial uds %s: %w", r.udsSocket, uErr)
		}
		sess = newUDSSession(uconn)
	} else {
		headers := make(http.Header)
		if tok := strings.TrimSpace(r.cfg.Token); tok != "" {
			switch strings.ToLower(strings.TrimSpace(r.cfg.AuthMode)) {
			case "header", "x-fdbase-plugin-token":
				headers.Set(HeaderPluginToken, tok)
			case "bearer", "authorization":
				headers.Set("Authorization", "Bearer "+tok)
			default:
				headers.Set(HeaderPluginToken, tok)
				headers.Set("Authorization", "Bearer "+tok)
			}
		}

		var (
			rawConnMu sync.Mutex
			rawConn   net.Conn
		)
		baseDialer := &net.Dialer{Timeout: r.cfg.RPCTimeout}
		wsTransport := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
			DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
				c, dErr := baseDialer.DialContext(dctx, network, addr)
				if dErr == nil {
					rawConnMu.Lock()
					rawConn = c
					rawConnMu.Unlock()
				}
				return c, dErr
			},
		}
		defer wsTransport.CloseIdleConnections()

		dialCtx, dialCancel := context.WithTimeout(ctx, r.cfg.RPCTimeout)
		conn, _, dErr := websocket.Dial(dialCtx, r.wsEndpoint, &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: wsTransport},
			HTTPHeader: headers,
		})
		dialCancel()
		if dErr != nil {
			return false, false, fmt.Errorf("dial %s: %w", sanitizeURLForError(r.wsEndpoint), sanitizeHTTPError(dErr, r.cfg.Token))
		}
		conn.SetReadLimit(defaultReadLimitBytes)

		rawConnMu.Lock()
		dialedRawConn := rawConn
		rawConnMu.Unlock()
		sess = newWSSession(conn, dialedRawConn)
	}

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	var wg sync.WaitGroup
	wg.Add(2)

	// Writer goroutine.
	go func() {
		defer wg.Done()
		defer sessCancel()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-sess.doneCh:
				return
			case frame := <-sess.sendCh:
				raw, mErr := json.Marshal(frame)
				if mErr != nil {
					continue
				}
				wctx, wcancel := context.WithTimeout(sessCtx, r.cfg.WriteTimeout)
				wErr := sess.writeFrame(wctx, raw)
				wcancel()
				if wErr != nil {
					return
				}
			}
		}
	}()

	// Reader goroutine.
	readErrCh := make(chan error, 1)
	go func() {
		defer wg.Done()
		defer sessCancel()
		for {
			data, rErr := sess.readFrame(sessCtx)
			if rErr != nil {
				readErrCh <- rErr
				return
			}
			var frame RPCFrame
			if uErr := json.Unmarshal(data, &frame); uErr != nil {
				_ = sess.tryEnqueue(RPCFrame{
					JSONRPC: JSONRPCVersion,
					Error:   &RPCError{Code: rpcCodeParseError, Message: "parse error: " + uErr.Error()},
				})
				continue
			}
			r.handleFrame(sessCtx, sess, &wg, frame)
		}
	}()

	// Handshake: `plugin.register` in wire v2 mode, or `channel.register` in legacy/auto mode
	// (with automatic fallback if a legacy host rejects `plugin.register` with -32601).
	regParams := RegisterParams{
		PluginSlug:          r.slug,
		Slug:                r.slug,
		Version:             Version,
		Transport:           transportName,
		Capabilities:        r.capabilities,
		Adapters:            append([]string(nil), r.adapterOrder...),
		AdapterCapabilities: r.adapterCaps,
		Manifest:            r.ManifestV2(transportName),
		Metadata:            map[string]string{"adapters": strings.Join(r.adapterOrder, ",")},
	}

	activeWireV2 := r.useWireV2
	regMethod := MethodChannelRegister
	if activeWireV2 {
		regMethod = MethodPluginRegister
	}

	regCtx, regCancel := context.WithTimeout(sessCtx, r.cfg.RPCTimeout)
	_, regErr := sess.call(regCtx, regMethod, regParams)
	regCancel()
	if regErr != nil && activeWireV2 && r.udsSocket == "" {
		var rpcErr *RPCError
		if errors.As(regErr, &rpcErr) && rpcErr.Code == rpcCodeMethodNotFound {
			activeWireV2 = false
			fbCtx, fbCancel := context.WithTimeout(sessCtx, r.cfg.RPCTimeout)
			_, regErr = sess.call(fbCtx, MethodChannelRegister, regParams)
			fbCancel()
		}
	}
	if regErr != nil {
		sessCancel()
		sess.close(websocket.StatusInternalError, regMethod+" failed")
		wg.Wait()
		return false, false, fmt.Errorf("%s failed: %w", regMethod, regErr)
	}

	registered = true
	r.setActiveSession(sess)
	defer r.clearActiveSession(sess)
	r.logger.Info("channel plugin registered",
		"slug", r.slug, "version", Version, "wire_v2", activeWireV2, "transport", transportName, "adapters", r.adapterOrder)

	// Heartbeat goroutine: `plugin.health` in wire v2 mode, `channel.ping` in legacy mode.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(r.cfg.PingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-sess.doneCh:
				return
			case <-ticker.C:
				pctx, pcancel := context.WithTimeout(sessCtx, r.cfg.RPCTimeout)
				if activeWireV2 {
					healthy := true
					resRaw, pErr := sess.call(pctx, MethodPluginHealth, PluginHealthReport{
						PluginSlug: r.slug,
						Healthy:    &healthy,
						State:      "ready",
						Details:    map[string]string{"adapters": strings.Join(r.adapterOrder, ",")},
					})
					pcancel()
					if pErr != nil {
						r.logger.Warn("plugin.health heartbeat failed; recycling session", "slug", r.slug, "err", pErr)
						sessCancel()
						return
					}
					var ack struct {
						OK bool `json:"ok"`
					}
					if err := json.Unmarshal(resRaw, &ack); err != nil || !ack.OK {
						r.logger.Warn("invalid plugin.health ack; recycling session", "slug", r.slug)
						sessCancel()
						return
					}
					r.pingCount.Add(1)
					continue
				}

				ts := time.Now().UTC().Unix()
				resRaw, pErr := sess.call(pctx, MethodChannelPing, PingParams{TS: ts})
				pcancel()
				if pErr != nil {
					r.logger.Warn("channel.ping failed; recycling session", "slug", r.slug, "err", pErr)
					sessCancel()
					return
				}
				var pong PongResult
				if err := json.Unmarshal(resRaw, &pong); err != nil || !pong.Pong {
					r.logger.Warn("invalid channel.ping pong response; recycling session", "slug", r.slug)
					sessCancel()
					return
				}
				r.pingCount.Add(1)
			}
		}
	}()

	<-sessCtx.Done()

	closeCode := websocket.StatusNormalClosure
	closeReason := "plugin shutting down"
	if ctx.Err() == nil {
		closeCode = websocket.StatusGoingAway
		closeReason = "session ended"
	}
	sess.close(closeCode, closeReason)
	wg.Wait()

	var readErr error
	select {
	case readErr = <-readErrCh:
	default:
	}
	if readErr != nil && r.udsSocket == "" {
		status := websocket.CloseStatus(readErr)
		if status == wsCloseAuthRevoked || status == wsClosePluginBanned {
			return registered, true, fmt.Errorf("control plane rejected plugin (close %d): %w", status, readErr)
		}
	}
	return registered, false, readErr
}

func (r *PluginRuntime) setActiveSession(sess *wsSession) {
	r.sessMu.Lock()
	r.session = sess
	r.sessMu.Unlock()

	r.readyMu.Lock()
	select {
	case <-r.readyCh:
	default:
		close(r.readyCh)
	}
	r.readyMu.Unlock()
}

func (r *PluginRuntime) clearActiveSession(sess *wsSession) {
	r.sessMu.Lock()
	if r.session == sess {
		r.session = nil
	}
	r.sessMu.Unlock()

	r.readyMu.Lock()
	select {
	case <-r.readyCh:
		r.readyCh = make(chan struct{})
	default:
	}
	r.readyMu.Unlock()
}

func (r *PluginRuntime) handleFrame(ctx context.Context, sess *wsSession, wg *sync.WaitGroup, frame RPCFrame) {
	hasMethod := strings.TrimSpace(frame.Method) != ""
	hasID := len(frame.ID) > 0 && strings.TrimSpace(string(frame.ID)) != "null"

	// Response to plugin-initiated JSON-RPC request (register / ping / inbound).
	if !hasMethod && hasID {
		key := canonicalRPCID(frame.ID)
		sess.pendingMu.Lock()
		ch, ok := sess.pending[key]
		if ok {
			delete(sess.pending, key)
		}
		sess.pendingMu.Unlock()
		if ok {
			ch <- frame
			close(ch)
		}
		return
	}

	if !hasMethod {
		return
	}

	// Wire v2 cancellation notification: cancel matching in-flight request context immediately.
	if frame.Method == MethodRPCCancel {
		var cp CancelParams
		if err := json.Unmarshal(frame.Params, &cp); err == nil {
			if key := canonicalRPCID(cp.ID); key != "" {
				sess.inFlightMu.Lock()
				entry, ok := sess.inFlight[key]
				sess.inFlightMu.Unlock()
				if ok && entry.cancel != nil {
					entry.cancel()
				}
			}
		}
		return
	}

	// Bounded concurrency semaphore + synchronous inFlight registration to prevent
	// goroutine leaks, duplicate-ID clobbering, and rpc.cancel races.
	select {
	case sess.reqSem <- struct{}{}:
	default:
		if hasID {
			_ = sess.tryEnqueue(RPCFrame{
				JSONRPC: JSONRPCVersion,
				ID:      frame.ID,
				Error:   &RPCError{Code: rpcCodeInternalError, Message: "too many concurrent requests"},
			})
		}
		return
	}

	reqCtx, reqCancel := context.WithCancel(ctx)
	idKey := ""
	var entry inFlightEntry
	if hasID {
		idKey = canonicalRPCID(frame.ID)
		sess.inFlightMu.Lock()
		if _, dup := sess.inFlight[idKey]; dup {
			sess.inFlightMu.Unlock()
			reqCancel()
			<-sess.reqSem
			_ = sess.tryEnqueue(RPCFrame{
				JSONRPC: JSONRPCVersion,
				ID:      frame.ID,
				Error:   &RPCError{Code: rpcCodeInvalidRequest, Message: fmt.Sprintf("duplicate in-flight request id %s", strings.TrimSpace(string(frame.ID)))},
			})
			return
		}
		sess.inFlightSeq++
		entry = inFlightEntry{seq: sess.inFlightSeq, cancel: reqCancel}
		sess.inFlight[idKey] = entry
		sess.inFlightMu.Unlock()
	}

	// Control-plane -> plugin JSON-RPC request tracked in session WaitGroup.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() { <-sess.reqSem }()
		if hasID {
			defer func() {
				sess.inFlightMu.Lock()
				if cur, ok := sess.inFlight[idKey]; ok && cur.seq == entry.seq {
					delete(sess.inFlight, idKey)
				}
				sess.inFlightMu.Unlock()
				reqCancel()
			}()
		} else {
			defer reqCancel()
		}

		var result any
		var rpcErr *RPCError

		if frame.JSONRPC != JSONRPCVersion {
			rpcErr = &RPCError{Code: rpcCodeInvalidRequest, Message: fmt.Sprintf("invalid jsonrpc version %q", frame.JSONRPC)}
		} else {
			switch frame.Method {
			case MethodChannelHealth:
				h := r.Health()
				h.Connected = true
				result = h

			case MethodPluginHealth:
				h := r.Health()
				result = extsdk.HealthStatus{
					Healthy:   h.OK,
					State:     "ready",
					Message:   "channel plugin ready",
					CheckedAt: time.Now().UTC(),
					Details: map[string]string{
						"slug":     h.Slug,
						"version":  h.Version,
						"adapters": strings.Join(h.Adapters, ","),
					},
				}

			case MethodChannelOutbound, MethodChannelUpdate:
				var params OutboundParams
				if err := json.Unmarshal(frame.Params, &params); err != nil {
					rpcErr = &RPCError{Code: rpcCodeInvalidParams, Message: "invalid " + frame.Method + " params: " + err.Error()}
				} else {
					if frame.Method == MethodChannelUpdate {
						params.Update = true
						if resolveUpdateMessageID(params) == "" {
							rpcErr = &RPCError{Code: rpcCodeInvalidParams, Message: "channel.update requires update_message_id, external_message_id, or reply_to"}
							break
						}
					}
					res, err := r.dispatchOutbound(reqCtx, params)
					if err != nil {
						code := rpcCodeInternalError
						switch {
						case errors.Is(err, errInvalidOutbound):
							code = rpcCodeInvalidParams
						case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
							code = rpcCodeCanceled
						}
						rpcErr = &RPCError{Code: code, Message: err.Error()}
					} else {
						result = res
					}
				}

			default:
				rpcErr = &RPCError{Code: rpcCodeMethodNotFound, Message: fmt.Sprintf("method %q not found", frame.Method)}
			}
		}

		if !hasID {
			return
		}
		resp := RPCFrame{
			JSONRPC: JSONRPCVersion,
			ID:      frame.ID,
			Error:   rpcErr,
		}
		if rpcErr == nil {
			b, err := json.Marshal(result)
			if err != nil {
				resp.Error = &RPCError{Code: rpcCodeInternalError, Message: err.Error()}
			} else {
				resp.Result = b
			}
		}
		_ = sess.enqueue(ctx, resp)
	}()
}

var errInvalidOutbound = errors.New("invalid outbound request")

func (r *PluginRuntime) resolveAdapter(hint string) (ProviderAdapter, error) {
	if len(r.adapters) == 1 {
		trimmed := strings.TrimSpace(hint)
		if trimmed == "" {
			return r.adapters[r.adapterOrder[0]], nil
		}
		// In single-adapter mode, channel_id may be a control-plane DB UUID or channel slug.
		if adp, ok := r.matchAdapterHint(trimmed); ok {
			return adp, nil
		}
		return r.adapters[r.adapterOrder[0]], nil
	}

	if adp, ok := r.matchAdapterHint(hint); ok {
		return adp, nil
	}
	return nil, fmt.Errorf("%w: unable to route channel_id %q among adapters [%s]",
		errInvalidOutbound, hint, strings.Join(r.adapterOrder, ", "))
}

func (r *PluginRuntime) matchAdapterHint(hint string) (ProviderAdapter, bool) {
	h := strings.TrimSpace(hint)
	if h == "" {
		return nil, false
	}
	if adp, ok := r.adapters[normalizeAdapterKey(h)]; ok {
		return adp, true
	}
	if idx := strings.IndexAny(h, ":/"); idx > 0 {
		if adp, ok := r.adapters[normalizeAdapterKey(h[:idx])]; ok {
			return adp, true
		}
	}
	return nil, false
}

func (r *PluginRuntime) dispatchOutbound(ctx context.Context, params OutboundParams) (*OutboundResult, error) {
	if params.Card != nil {
		if err := params.Card.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %v", errInvalidOutbound, err)
		}
	} else if strings.TrimSpace(params.Text) == "" {
		return nil, fmt.Errorf("%w: either card or text is required", errInvalidOutbound)
	}

	adp, err := r.resolveAdapter(params.ChannelID)
	if err != nil {
		return nil, err
	}
	return adp.Send(ctx, r.httpClient, params)
}

// SendInbound pushes a normalized inbound message/event to control plane over Reverse WS.
func (r *PluginRuntime) SendInbound(ctx context.Context, params InboundParams) (json.RawMessage, error) {
	r.sessMu.RLock()
	sess := r.session
	r.sessMu.RUnlock()
	if sess == nil {
		return nil, ErrNotConnected
	}
	callCtx, cancel := context.WithTimeout(ctx, r.cfg.RPCTimeout)
	defer cancel()
	return sess.call(callCtx, MethodChannelInbound, params)
}

func (r *PluginRuntime) emitBackgroundInbound(ctx context.Context, params InboundParams) error {
	_, err := r.SendInbound(ctx, params)
	if !errors.Is(err, ErrNotConnected) {
		return err
	}
	// Briefly wait for Reverse WS reconnect before retrying once so Socket Mode events
	// arriving during a transient reconnect are delivered cleanly.
	waitCtx, cancel := context.WithTimeout(ctx, min(r.cfg.RPCTimeout, 3*time.Second))
	defer cancel()
	if wErr := r.WaitConnected(waitCtx); wErr != nil {
		return ErrNotConnected
	}
	_, err = r.SendInbound(ctx, params)
	return err
}

func (r *PluginRuntime) startWebhookServer(addr string) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		h := r.Health()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(h)
	})
	mux.HandleFunc("/webhook", r.handleWebhookHTTP)
	mux.HandleFunc("/webhook/", r.handleWebhookHTTP)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	r.webhookMu.Lock()
	r.webhookAddr = ln.Addr().String()
	r.webhookSrv = srv
	r.webhookMu.Unlock()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.logger.Error("webhook server exited", "err", err)
		}
	}()
	return nil
}

func (r *PluginRuntime) stopWebhookServer() {
	r.webhookMu.Lock()
	srv := r.webhookSrv
	r.webhookSrv = nil
	r.webhookMu.Unlock()
	if srv != nil {
		srv.SetKeepAlivesEnabled(false)
		shutCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			_ = srv.Close()
		}
	}
}

func (r *PluginRuntime) reserveDeliveryID(id string, now time.Time) bool {
	if id == "" {
		return true
	}
	r.dedupMu.Lock()
	defer r.dedupMu.Unlock()

	if r.dedupSeen == nil {
		r.dedupSeen = make(map[string]time.Time)
	}
	// Evict expired entries from the front of the insertion queue.
	head := 0
	for head < len(r.dedupOrder) {
		oldest := r.dedupOrder[head]
		exp, ok := r.dedupSeen[oldest]
		if !ok || now.After(exp) {
			delete(r.dedupSeen, oldest)
			r.dedupOrder[head] = ""
			head++
			continue
		}
		break
	}
	if head > 0 {
		rem := copy(r.dedupOrder, r.dedupOrder[head:])
		clear(r.dedupOrder[rem:])
		r.dedupOrder = r.dedupOrder[:rem]
	}
	if exp, exists := r.dedupSeen[id]; exists && now.Before(exp) {
		return false
	}
	// Enforce hard entry cap.
	evicted := 0
	for len(r.dedupSeen) >= defaultDedupMaxEntries && evicted < len(r.dedupOrder) {
		oldest := r.dedupOrder[evicted]
		delete(r.dedupSeen, oldest)
		r.dedupOrder[evicted] = ""
		evicted++
	}
	if evicted > 0 {
		rem := copy(r.dedupOrder, r.dedupOrder[evicted:])
		clear(r.dedupOrder[rem:])
		r.dedupOrder = r.dedupOrder[:rem]
	}
	r.dedupSeen[id] = now.Add(defaultDedupTTL)
	r.dedupOrder = append(r.dedupOrder, id)
	return true
}

func (r *PluginRuntime) releaseDeliveryID(id string) {
	if id == "" {
		return
	}
	r.dedupMu.Lock()
	delete(r.dedupSeen, id)
	r.dedupMu.Unlock()
}

func (r *PluginRuntime) maxWebhookBodyBytes() int64 {
	if r.cfg.MaxWebhookBodyBytes > 0 {
		return r.cfg.MaxWebhookBodyBytes
	}
	return defaultWebhookMaxBody
}

func (r *PluginRuntime) handleWebhookHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	hint := strings.TrimPrefix(req.URL.Path, "/webhook")
	hint = strings.Trim(hint, "/")
	if hint == "" {
		hint = req.Header.Get("X-FDBase-Adapter")
	}

	// Handle provider HTTP GET webhook verification handshakes (e.g. Meta WhatsApp Cloud hub.verify_token).
	if req.Method == http.MethodGet {
		if adp, err := r.resolveAdapter(hint); err == nil {
			if ch, ok := adp.(WebhookChallengeHandler); ok {
				if status, contentType, respBody, handled := ch.VerifyChallenge(req); handled {
					if contentType != "" {
						w.Header().Set("Content-Type", contentType)
					}
					w.WriteHeader(status)
					_, _ = w.Write(respBody)
					return
				}
			}
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if req.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	maxBody := r.maxWebhookBodyBytes()
	req.Body = http.MaxBytesReader(w, req.Body, maxBody)
	body, err := io.ReadAll(req.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, fmt.Sprintf("webhook payload exceeds max bytes (%d)", maxBody), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	// Optional Mode B HMAC signature verification.
	modeBVerified := false
	if strings.TrimSpace(r.cfg.WebhookSecret) != "" {
		if err := VerifyModeBWebhook(
			r.cfg.WebhookSecret,
			req.Header.Get(HeaderFDBaseTimestamp),
			req.Header.Get(HeaderFDBaseSignature),
			body,
			time.Now().UTC(),
			DefaultReplayWindow,
		); err != nil {
			http.Error(w, "unauthorized webhook: "+err.Error(), http.StatusUnauthorized)
			return
		}
		modeBVerified = true
	}

	adp, err := r.resolveAdapter(hint)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Fail closed when neither Mode B secret nor adapter-native webhook secret is configured
	// (prevents --adapter all from accepting unauthenticated webhooks for unconfigured providers).
	if !modeBVerified && !adp.HasWebhookSecret() && !r.cfg.AllowInsecureWebhooks {
		http.Error(w, "unauthorized webhook: no webhook secret configured for adapter "+adp.AdapterKey(), http.StatusUnauthorized)
		return
	}

	flatHeaders := make(map[string]string, len(req.Header)+1)
	for k, vals := range req.Header {
		if len(vals) == 0 || strings.ContainsRune(k, '\x00') {
			continue
		}
		// Never forward unverified X-FDBase-Signature to adapters.
		if !modeBVerified && strings.EqualFold(k, HeaderFDBaseSignature) {
			continue
		}
		flatHeaders[k] = vals[0]
	}
	if modeBVerified {
		flatHeaders[internalModeBVerifiedKey] = "1"
	}

	var inbounds []InboundParams
	if bp, ok := adp.(BatchWebhookParser); ok {
		inbounds, err = bp.ParseWebhookBatch(flatHeaders, body)
	} else {
		var single *InboundParams
		single, err = adp.ParseWebhook(flatHeaders, body)
		if err == nil && single != nil {
			inbounds = []InboundParams{*single}
		}
	}
	if err != nil {
		var challenge *webhookChallengeError
		if errors.As(err, &challenge) {
			if challenge.ContentType != "" {
				w.Header().Set("Content-Type", challenge.ContentType)
			}
			w.WriteHeader(challenge.StatusCode)
			_, _ = w.Write(challenge.Body)
			return
		}
		status := http.StatusBadRequest
		if errors.Is(err, errUnauthorizedWebhook) {
			status = http.StatusUnauthorized
		}
		http.Error(w, "invalid webhook payload: "+err.Error(), status)
		return
	}

	// Deduplicate verified deliveries carrying X-FDBase-Delivery-Id using a bounded TTL cache.
	deliveryID := strings.TrimSpace(req.Header.Get(HeaderFDBaseDeliveryID))
	if deliveryID != "" && !r.reserveDeliveryID(deliveryID, time.Now().UTC()) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":          true,
			"duplicate":   true,
			"delivery_id": deliveryID,
		})
		return
	}

	var (
		firstAck json.RawMessage
		results  = make([]json.RawMessage, 0, len(inbounds))
	)
	for i, item := range inbounds {
		ackRaw, sendErr := r.SendInbound(req.Context(), item)
		if sendErr != nil {
			if i == 0 {
				r.releaseDeliveryID(deliveryID)
			}
			status := http.StatusBadGateway
			if errors.Is(sendErr, ErrNotConnected) {
				status = http.StatusServiceUnavailable
			}
			http.Error(w, "forward channel.inbound failed: "+sendErr.Error(), status)
			return
		}
		if i == 0 {
			firstAck = ackRaw
		}
		results = append(results, json.RawMessage(ackRaw))
	}

	w.Header().Set("Content-Type", "application/json")
	respObj := map[string]any{
		"ok":         true,
		"channel_id": inbounds[0].ChannelID,
		"count":      len(inbounds),
		"result":     json.RawMessage(firstAck),
	}
	if len(results) > 1 {
		respObj["results"] = results
	}
	_ = json.NewEncoder(w).Encode(respObj)
}
