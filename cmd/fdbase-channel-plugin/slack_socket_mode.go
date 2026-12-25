package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	defaultSocketModeInitialBackoff = 500 * time.Millisecond
	defaultSocketModeMaxBackoff     = 30 * time.Second
	defaultSocketModeDialTimeout    = 15 * time.Second
	defaultSocketModeMaxWorkers     = 32
	defaultSocketModeDedupMax       = 4096
	defaultSocketModeDedupTTL       = 10 * time.Minute
)

var (
	smCGNATPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	smBenchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	smAWSMetaV6       = netip.MustParseAddr("fd00:ec2::254")
)

// BackgroundIngressRunner is optionally implemented by channel adapters that maintain
// a persistent inbound connection directly to the IM provider (e.g. Slack Socket Mode).
type BackgroundIngressRunner interface {
	HasBackgroundIngress() bool
	RunIngress(ctx context.Context, client *http.Client, emit func(context.Context, InboundParams) error, logger *slog.Logger) error
}

type slackSocketEnvelope struct {
	EnvelopeID             string          `json:"envelope_id"`
	Type                   string          `json:"type"`
	Reason                 string          `json:"reason,omitempty"`
	Payload                json.RawMessage `json:"payload,omitempty"`
	AcceptsResponsePayload bool            `json:"accepts_response_payload,omitempty"`
}

type slackSocketAck struct {
	EnvelopeID string `json:"envelope_id"`
}

type socketModeDedup struct {
	mu    sync.Mutex
	seen  map[string]time.Time
	order []string
	max   int
	ttl   time.Duration
}

func newSocketModeDedup(maxEntries int, ttl time.Duration) *socketModeDedup {
	if maxEntries <= 0 {
		maxEntries = defaultSocketModeDedupMax
	}
	if ttl <= 0 {
		ttl = defaultSocketModeDedupTTL
	}
	return &socketModeDedup{
		seen:  make(map[string]time.Time, min(maxEntries, 256)),
		order: make([]string, 0, min(maxEntries, 256)),
		max:   maxEntries,
		ttl:   ttl,
	}
}

func (d *socketModeDedup) claim(id string, now time.Time) bool {
	if id == "" {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	head := 0
	for head < len(d.order) {
		k := d.order[head]
		exp, ok := d.seen[k]
		if !ok || !now.Before(exp) {
			delete(d.seen, k)
			d.order[head] = ""
			head++
			continue
		}
		break
	}
	if head > 0 {
		rem := copy(d.order, d.order[head:])
		clear(d.order[rem:])
		d.order = d.order[:rem]
	}
	if exp, exists := d.seen[id]; exists && now.Before(exp) {
		return false
	}
	evicted := 0
	for len(d.seen) >= d.max && evicted < len(d.order) {
		delete(d.seen, d.order[evicted])
		d.order[evicted] = ""
		evicted++
	}
	if evicted > 0 {
		rem := copy(d.order, d.order[evicted:])
		clear(d.order[rem:])
		d.order = d.order[:rem]
	}
	d.seen[id] = now.Add(d.ttl)
	d.order = append(d.order, id)
	return true
}

func (a *slackAdapter) HasBackgroundIngress() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.appToken != "" && !a.dryRun
}

func (a *slackAdapter) RunIngress(
	ctx context.Context,
	client *http.Client,
	emit func(context.Context, InboundParams) error,
	logger *slog.Logger,
) error {
	a.mu.RLock()
	appToken := a.appToken
	apiBase := a.apiBaseURL
	initBackoff := a.socketInitialBackoff
	maxBackoff := a.socketMaxBackoff
	dryRun := a.dryRun
	a.mu.RUnlock()

	if appToken == "" || dryRun {
		return nil
	}
	if apiBase == "" {
		apiBase = "https://slack.com"
	}
	if initBackoff <= 0 {
		initBackoff = defaultSocketModeInitialBackoff
	}
	if maxBackoff <= 0 {
		maxBackoff = defaultSocketModeMaxBackoff
	}
	if maxBackoff < initBackoff {
		maxBackoff = initBackoff
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	safeClient := ensureSafeHTTPClient(client)
	dedup := newSocketModeDedup(defaultSocketModeDedupMax, defaultSocketModeDedupTTL)
	backoff := initBackoff

	for {
		if ctx.Err() != nil {
			return nil
		}

		connected, fastReconnect, err := a.runSocketModeSession(ctx, safeClient, apiBase, appToken, emit, logger, dedup)
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			backoff = initBackoff
		}

		var wait time.Duration
		if fastReconnect {
			// Slack requested graceful connection rotation (disconnect envelope);
			// reconnect promptly with small jitter to avoid thundering herds.
			wait = socketModeJitter(min(initBackoff/2, 200*time.Millisecond))
			logger.Info("slack socket mode rotating connection per disconnect envelope", "wait", wait.String())
		} else {
			wait = backoff + socketModeJitter(backoff/4)
			if err != nil {
				logger.Warn("slack socket mode session ended; scheduling reconnect",
					"backoff", wait.String(),
					"err", scrubSecrets(err.Error(), appToken))
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}

		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
	}
}

func (a *slackAdapter) runSocketModeSession(
	ctx context.Context,
	client *http.Client,
	apiBase string,
	appToken string,
	emit func(context.Context, InboundParams) error,
	logger *slog.Logger,
	dedup *socketModeDedup,
) (connected bool, fastReconnect bool, err error) {
	wsURL, err := openSlackSocketModeURL(ctx, client, apiBase, appToken)
	if err != nil {
		return false, false, err
	}

	conn, closeTransport, err := dialSlackSocketModeWS(ctx, wsURL, apiBase, appToken)
	if err != nil {
		return false, false, err
	}
	defer closeTransport()

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	var (
		writeMu sync.Mutex
		wg      sync.WaitGroup
		sem     = make(chan struct{}, defaultSocketModeMaxWorkers)
	)

	sendAck := func(envelopeID string) error {
		if envelopeID == "" {
			return nil
		}
		raw, mErr := json.Marshal(slackSocketAck{EnvelopeID: envelopeID})
		if mErr != nil {
			return mErr
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, wcancel := context.WithTimeout(sessCtx, defaultWriteTimeout)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, raw)
	}

	defer func() {
		sessCancel()
		_ = conn.Close(websocket.StatusNormalClosure, "closing socket mode")
		_ = conn.CloseNow()
		wg.Wait()
	}()

	for {
		msgType, data, rErr := conn.Read(sessCtx)
		if rErr != nil {
			if ctx.Err() != nil {
				return connected, false, nil
			}
			return connected, false, fmt.Errorf("slack socket mode read: %w", sanitizeHTTPError(rErr, appToken))
		}
		if msgType != websocket.MessageText && msgType != websocket.MessageBinary {
			continue
		}

		var env slackSocketEnvelope
		if uErr := json.Unmarshal(data, &env); uErr != nil {
			logger.Warn("slack socket mode invalid envelope JSON", "err", uErr)
			continue
		}

		switch env.Type {
		case "hello":
			connected = true
			logger.Info("slack socket mode connected")
			continue

		case "disconnect":
			logger.Info("slack socket mode received disconnect", "reason", env.Reason)
			return connected, true, nil
		}

		// Slack Socket Mode requires acknowledging every envelope with an envelope_id within 3s.
		if env.EnvelopeID != "" {
			if ackErr := sendAck(env.EnvelopeID); ackErr != nil {
				return connected, false, fmt.Errorf("slack socket mode ack failed: %w", sanitizeHTTPError(ackErr, appToken))
			}
			if !dedup.claim(env.EnvelopeID, time.Now().UTC()) {
				continue
			}
		}

		inbound, ignored, parseErr := a.parseSlackSocketEnvelope(env)
		if ignored {
			continue
		}
		if parseErr != nil {
			logger.Warn("slack socket mode envelope ignored", "type", env.Type, "err", parseErr)
			continue
		}
		if inbound == nil || emit == nil {
			continue
		}

		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return connected, false, nil
		}
		inCopy := *inbound
		envType := env.Type
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// Use the runtime ctx (NOT sessCtx) so already-ACKed envelopes finish forwarding
			// to the FDBase control plane even if Slack sends `disconnect` or drops the WS right after ACK.
			if emitErr := emit(ctx, inCopy); emitErr != nil && ctx.Err() == nil {
				logger.Warn("slack socket mode inbound forward failed", "type", envType, "err", emitErr)
			}
		}()
	}
}

func openSlackSocketModeURL(ctx context.Context, client *http.Client, apiBase, appToken string) (string, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(apiBase), "/") + "/api/apps.connections.open"
	_, respBody, err := postJSONSecure(ctx, client, endpoint, bearerTokenToHeader(appToken), nil, appToken)
	if err != nil {
		return "", fmt.Errorf("slack apps.connections.open: %w", err)
	}
	var parsed struct {
		OK    bool   `json:"ok"`
		URL   string `json:"url"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("decode slack apps.connections.open response: %w", err)
	}
	if !parsed.OK {
		errMsg := truncateErrorSnippet([]byte(parsed.Error), maxErrorBodySnippetBytes, appToken)
		if errMsg == "" {
			errMsg = "unknown error"
		}
		return "", fmt.Errorf("slack apps.connections.open api error: %s", errMsg)
	}
	wsURL := strings.TrimSpace(parsed.URL)
	if err := validateSocketModeURL(wsURL, apiBase); err != nil {
		return "", err
	}
	return wsURL, nil
}

func isDefaultSlackAPIBase(apiBase string) bool {
	u, err := url.Parse(strings.TrimSpace(apiBase))
	if err != nil {
		return true
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	return host == "" || host == "slack.com"
}

func isAllowedSlackWSHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	if h == "slack.com" || strings.HasSuffix(h, ".slack.com") || strings.HasSuffix(h, ".slack-msgs.com") {
		return true
	}
	return false
}

func isBlockedSocketIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		!addr.IsGlobalUnicast() {
		return true
	}
	return smCGNATPrefix.Contains(addr) || smBenchmarkPrefix.Contains(addr) || addr == smAWSMetaV6
}

func validateSocketModeURL(rawWSURL, apiBase string) error {
	rawWSURL = strings.TrimSpace(rawWSURL)
	if rawWSURL == "" {
		return errors.New("slack apps.connections.open returned empty websocket url")
	}
	u, err := url.Parse(rawWSURL)
	if err != nil || u.Hostname() == "" {
		return errors.New("slack socket mode returned invalid websocket url")
	}
	if u.User != nil {
		return errors.New("slack socket mode websocket url must not contain embedded credentials")
	}

	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))

	if isDefaultSlackAPIBase(apiBase) {
		if scheme != "wss" {
			return fmt.Errorf("slack socket mode refuses non-wss scheme %q", u.Scheme)
		}
		if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
			return fmt.Errorf("slack socket mode refuses raw IP host %q", ip.String())
		}
		if !isAllowedSlackWSHost(host) {
			return fmt.Errorf("slack socket mode refuses non-slack host %q", host)
		}
		return nil
	}

	// Custom api_base_url (e.g. local httptest server or isolated test/proxy relay):
	// strictly pin the Socket Mode WS host to the configured api_base_url host (anti-SSRF)
	// and never allow TLS downgrade when api_base_url uses https.
	baseU, bErr := url.Parse(strings.TrimSpace(apiBase))
	if bErr != nil || baseU.Hostname() == "" {
		return errors.New("invalid slack api_base_url")
	}
	if scheme != "ws" && scheme != "wss" {
		return fmt.Errorf("slack socket mode refuses unsupported scheme %q", u.Scheme)
	}
	if strings.EqualFold(baseU.Scheme, "https") && scheme != "wss" {
		return fmt.Errorf("slack socket mode refuses ws:// downgrade from https api_base_url")
	}
	baseHost := strings.ToLower(strings.TrimSuffix(baseU.Hostname(), "."))
	if host != baseHost {
		return fmt.Errorf("slack socket mode refuses cross-host websocket url %q (expected %q)", host, baseHost)
	}
	return nil
}

func dialSlackSocketModeWS(ctx context.Context, wsURL, apiBase, appToken string) (*websocket.Conn, func(), error) {
	baseDialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	enforcePublicIP := isDefaultSlackAPIBase(apiBase)

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			if !enforcePublicIP {
				return baseDialer.DialContext(dctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid socket mode dial address")
			}
			if ip, err := netip.ParseAddr(host); err == nil {
				if isBlockedSocketIP(ip) {
					return nil, fmt.Errorf("socket mode blocked non-public IP %s", ip.String())
				}
				return baseDialer.DialContext(dctx, network, net.JoinHostPort(ip.String(), port))
			}
			resolved, err := net.DefaultResolver.LookupIPAddr(dctx, host)
			if err != nil || len(resolved) == 0 {
				return nil, fmt.Errorf("socket mode dns lookup failed for %q", host)
			}
			safeIPs := make([]netip.Addr, 0, len(resolved))
			for _, r := range resolved {
				addrIP, ok := netip.AddrFromSlice(r.IP)
				if !ok || isBlockedSocketIP(addrIP) {
					return nil, fmt.Errorf("socket mode blocked resolved non-public IP for %q", host)
				}
				safeIPs = append(safeIPs, addrIP.Unmap())
			}
			var lastErr error
			for _, ip := range safeIPs {
				conn, dErr := baseDialer.DialContext(dctx, network, net.JoinHostPort(ip.String(), port))
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
			}
			return nil, lastErr
		},
	}

	dialClient := &http.Client{
		Transport:     transport,
		CheckRedirect: rejectOutboundRedirect,
	}

	dialCtx, cancel := context.WithTimeout(ctx, defaultSocketModeDialTimeout)
	defer cancel()

	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: dialClient,
	})
	if err != nil {
		transport.CloseIdleConnections()
		return nil, func() {}, fmt.Errorf("dial slack socket mode %s: %w", sanitizeURLForError(wsURL), sanitizeHTTPError(err, appToken))
	}
	conn.SetReadLimit(defaultReadLimitBytes)
	return conn, transport.CloseIdleConnections, nil
}

func (a *slackAdapter) parseSlackSocketEnvelope(env slackSocketEnvelope) (*InboundParams, bool, error) {
	switch env.Type {
	case "events_api", "interactive":
		in, err := a.parseSlackPayload(env.Payload)
		if err != nil {
			if errors.Is(err, errSlackEventIgnored) {
				return nil, true, nil
			}
			return nil, false, err
		}
		return in, false, nil

	case "slash_commands":
		var cmd struct {
			Command     string `json:"command"`
			Text        string `json:"text"`
			ChannelID   string `json:"channel_id"`
			UserID      string `json:"user_id"`
			UserName    string `json:"user_name"`
			TriggerID   string `json:"trigger_id"`
		}
		if err := json.Unmarshal(env.Payload, &cmd); err != nil {
			return nil, false, fmt.Errorf("parse slack slash_commands payload: %w", err)
		}
		fullText := strings.TrimSpace(strings.TrimSpace(cmd.Command) + " " + strings.TrimSpace(cmd.Text))
		if fullText == "" {
			return nil, true, nil
		}
		return &InboundParams{
			ChannelID:        a.AdapterKey(),
			ExternalThreadID: cmd.ChannelID,
			ExternalUserID:   "slack:" + cmd.UserID,
			SenderName:       cmd.UserName,
			Text:             fullText,
			RawEvent:         buildRawEventWithMsgID("inbound_message", a.AdapterKey(), "", "", "", env.EnvelopeID, cmd.TriggerID, env.Payload),
		}, false, nil

	default:
		return nil, true, nil
	}
}

func socketModeJitter(maxJitter time.Duration) time.Duration {
	if maxJitter <= 0 {
		return 0
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return maxJitter / 2
	}
	n := binary.LittleEndian.Uint64(b[:])
	return time.Duration(n % uint64(maxJitter))
}
