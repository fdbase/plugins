package main

import (
	"context"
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
)

const (
	defaultPingInterval   = 25 * time.Second
	defaultWriteTimeout   = 5 * time.Second
	defaultRPCTimeout     = 15 * time.Second
	defaultInitialBackoff = 500 * time.Millisecond
	defaultMaxBackoff     = 30 * time.Second
	defaultReadLimitBytes = 4 << 20 // 4 MiB
	defaultSendQueueSize  = 128

	// Terminal close codes signaling the plugin to stop reconnecting.
	wsCloseAuthRevoked  websocket.StatusCode = 4401
	wsClosePluginBanned websocket.StatusCode = 4403
)

// ErrNotConnected is returned when channel.inbound is called while Reverse WS is offline.
var ErrNotConnected = errors.New("reverse websocket session is not connected")

// RuntimeConfig configures the Reverse WebSocket channel plugin runtime.
type RuntimeConfig struct {
	ServerURL      string
	Token          string
	AuthMode       string // "" or "both" (default), "header" (X-FDBase-Plugin-Token), "bearer" (Authorization: Bearer)
	Adapter        string
	Slug           string
	WebhookListen  string
	WebhookSecret  string
	AdapterConfigs map[string]map[string]any
	DryRun         bool
	PingInterval   time.Duration
	WriteTimeout   time.Duration
	RPCTimeout     time.Duration
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	HTTPClient     *http.Client
	Logger         *slog.Logger
}

type wsSession struct {
	conn      *websocket.Conn
	rawConn   net.Conn
	sendCh    chan RPCFrame
	doneCh    chan struct{}
	closeOnce sync.Once
	reqSeq    atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan RPCFrame
}

func newWSSession(conn *websocket.Conn, rawConn net.Conn) *wsSession {
	return &wsSession{
		conn:    conn,
		rawConn: rawConn,
		sendCh:  make(chan RPCFrame, defaultSendQueueSize),
		doneCh:  make(chan struct{}),
		pending: make(map[string]chan RPCFrame),
	}
}

func (s *wsSession) close(code websocket.StatusCode, reason string) {
	s.closeOnce.Do(func() {
		close(s.doneCh)

		s.pendingMu.Lock()
		for k, ch := range s.pending {
			close(ch)
			delete(s.pending, k)
		}
		s.pendingMu.Unlock()

		// Bound the RFC 6455 close handshake via the underlying net.Conn deadline so
		// coder/websocket's internal 5s waitCloseHandshake() can never stall shutdown,
		// then guarantee immediate teardown with CloseNow().
		if s.rawConn != nil {
			_ = s.rawConn.SetDeadline(time.Now().Add(150 * time.Millisecond))
			_ = s.conn.Close(code, reason)
			_ = s.conn.CloseNow()
		} else {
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
	adapters     map[string]ProviderAdapter
	adapterOrder []string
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

	readyMu sync.Mutex
	readyCh chan struct{}
}

// NewPluginRuntime validates cfg and initializes the requested official IM adapter(s).
func NewPluginRuntime(cfg RuntimeConfig) (*PluginRuntime, error) {
	if strings.TrimSpace(cfg.ServerURL) == "" {
		return nil, errors.New("--server-url (or FDBASE_SERVER_URL) is required")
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
		for _, c := range adp.Capabilities() {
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

	wsEndpoint, err := buildWSEndpoint(cfg.ServerURL, slug)
	if err != nil {
		return nil, err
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
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return &PluginRuntime{
		cfg:          cfg,
		slug:         slug,
		wsEndpoint:   wsEndpoint,
		adapters:     adapters,
		adapterOrder: keys,
		capabilities: caps,
		httpClient:   httpClient,
		logger:       logger,
		startedAt:    time.Now().UTC(),
		readyCh:      make(chan struct{}),
	}, nil
}

func buildWSEndpoint(serverURL, slug string) (string, error) {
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
		u.Path = cleanPath + "/api/v1/ext/channels/" + url.PathEscape(slug) + "/ws"
	}
	return u.String(), nil
}

// Slug returns the plugin slug registered on the control plane.
func (r *PluginRuntime) Slug() string { return r.slug }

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

// Run starts the optional webhook HTTP server and maintains the Reverse WS session with
// exponential-backoff reconnection until ctx is cancelled or the server closes with a terminal code.
func (r *PluginRuntime) Run(ctx context.Context) error {
	if strings.TrimSpace(r.cfg.WebhookListen) != "" {
		if err := r.startWebhookServer(r.cfg.WebhookListen); err != nil {
			return fmt.Errorf("start webhook server: %w", err)
		}
		defer r.stopWebhookServer()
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
	conn, _, err := websocket.Dial(dialCtx, r.wsEndpoint, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: wsTransport},
		HTTPHeader: headers,
	})
	dialCancel()
	if err != nil {
		return false, false, fmt.Errorf("dial %s: %w", r.wsEndpoint, err)
	}
	conn.SetReadLimit(defaultReadLimitBytes)

	rawConnMu.Lock()
	dialedRawConn := rawConn
	rawConnMu.Unlock()

	sess := newWSSession(conn, dialedRawConn)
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
				wErr := conn.Write(wctx, websocket.MessageText, raw)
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
			msgType, data, rErr := conn.Read(sessCtx)
			if rErr != nil {
				readErrCh <- rErr
				return
			}
			if msgType != websocket.MessageText && msgType != websocket.MessageBinary {
				continue
			}
			var frame RPCFrame
			if uErr := json.Unmarshal(data, &frame); uErr != nil {
				_ = sess.enqueue(sessCtx, RPCFrame{
					JSONRPC: JSONRPCVersion,
					Error:   &RPCError{Code: rpcCodeParseError, Message: "parse error: " + uErr.Error()},
				})
				continue
			}
			r.handleFrame(sessCtx, sess, frame)
		}
	}()

	// Handshake: channel.register
	regCtx, regCancel := context.WithTimeout(sessCtx, r.cfg.RPCTimeout)
	_, regErr := sess.call(regCtx, MethodChannelRegister, RegisterParams{
		Slug:         r.slug,
		Version:      Version,
		Capabilities: r.capabilities,
		Adapters:     append([]string(nil), r.adapterOrder...),
	})
	regCancel()
	if regErr != nil {
		sessCancel()
		sess.close(websocket.StatusInternalError, "channel.register failed")
		wg.Wait()
		return false, false, fmt.Errorf("channel.register failed: %w", regErr)
	}

	registered = true
	r.setActiveSession(sess)
	defer r.clearActiveSession(sess)
	r.logger.Info("channel plugin registered over reverse ws",
		"slug", r.slug, "version", Version, "adapters", r.adapterOrder)

	// Heartbeat goroutine: periodic channel.ping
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
	if readErr != nil {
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

func (r *PluginRuntime) handleFrame(ctx context.Context, sess *wsSession, frame RPCFrame) {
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

	// Control-plane -> plugin JSON-RPC request.
	go func() {
		var result any
		var rpcErr *RPCError

		if frame.JSONRPC != JSONRPCVersion {
			rpcErr = &RPCError{Code: rpcCodeInvalidRequest, Message: fmt.Sprintf("invalid jsonrpc version %q", frame.JSONRPC)}
		} else {
			switch frame.Method {
			case MethodChannelHealth:
				result = r.Health()

			case MethodChannelOutbound:
				var params OutboundParams
				if err := json.Unmarshal(frame.Params, &params); err != nil {
					rpcErr = &RPCError{Code: rpcCodeInvalidParams, Message: "invalid channel.outbound params: " + err.Error()}
				} else {
					res, err := r.dispatchOutbound(ctx, params)
					if err != nil {
						code := rpcCodeInternalError
						if errors.Is(err, errInvalidOutbound) {
							code = rpcCodeInvalidParams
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

func (r *PluginRuntime) handleWebhookHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(req.Body, defaultReadLimitBytes))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	// Optional Mode B HMAC signature verification.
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
	}

	hint := strings.TrimPrefix(req.URL.Path, "/webhook")
	hint = strings.Trim(hint, "/")
	if hint == "" {
		hint = req.Header.Get("X-FDBase-Adapter")
	}
	adp, err := r.resolveAdapter(hint)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	flatHeaders := make(map[string]string, len(req.Header))
	for k, vals := range req.Header {
		if len(vals) > 0 {
			flatHeaders[k] = vals[0]
		}
	}

	inbound, err := adp.ParseWebhook(flatHeaders, body)
	if err != nil {
		http.Error(w, "invalid webhook payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	ackRaw, err := r.SendInbound(req.Context(), *inbound)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrNotConnected) {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, "forward channel.inbound failed: "+err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"channel_id": inbound.ChannelID,
		"result":     json.RawMessage(ackRaw),
	})
}
