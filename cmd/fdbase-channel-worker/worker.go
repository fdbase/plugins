package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/netsec"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	internalchannelkit "github.com/fdbase/plugins/internal/channelkit"
	"github.com/fdbase/plugins/internal/netsecutil"
	"github.com/fdbase/plugins/internal/wireenv"
)

const (
	DefaultShutdownTimeout = 10 * time.Second
	DefaultHTTPTimeout     = 15 * time.Second

	MethodChannelSendCard   = "channel.send_card"
	MethodChannelUpdateCard = "channel.update_card"
	MethodChannelRenderCard = "channel.render_card"
	MethodChannelOutbound   = "channel.outbound"
	MethodChannelUpdate     = "channel.update"
)

// WorkerConfig configures the multiplexed UID 10002 IM channel worker.
type WorkerConfig struct {
	Version         string
	Plugins         string // "all" or comma-separated channel slugs
	Transport       string // unix_socket | reverse_ws | streamable_http
	Endpoint        string
	SocketPath      string
	Token           string
	TokensJSON      string
	ShutdownTimeout time.Duration
	HTTPTimeout     time.Duration
	DryRun          bool
	Logger          *slog.Logger

	// Optional test hooks (nil in production).
	DialerFactory    func(slug string) func(ctx context.Context) (wireclient.Transport, error)
	AllowPrivateHTTP bool
	HTTPTransport    http.RoundTripper
	Now              func() time.Time
}

// ParseTokensJSON parses an optional JSON map of per-slug plugin auth tokens.
func ParseTokensJSON(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil, fmt.Errorf("channel-worker: invalid --tokens-json: %w", err)
	}
	out := make(map[string]string, len(parsed))
	for k, v := range parsed {
		slug := strings.TrimSpace(k)
		if slug == "" {
			return nil, errors.New("channel-worker: empty slug key in --tokens-json")
		}
		out[slug] = strings.TrimSpace(v)
	}
	return out, nil
}

// ChannelSlot is a strictly isolated per-channel runtime slot within MultiplexWorker.
// It intentionally holds ZERO persistent tenant secrets (no tenant tokens, no webhook secrets,
// no app secrets); all tenant credentials are supplied transiently per RPC or via host.vault.get.
type ChannelSlot struct {
	Spec          ChannelSpec
	Manifest      *extsdk.ManifestV2
	WireConfig    wireclient.Config
	Client        *wireclient.Client
	HTTPClient    *http.Client
	EgressDomains []string
	DryRun        bool

	now      func() time.Time
	logger   *slog.Logger
	requests atomic.Int64
	closed   atomic.Bool
}

type channelSendRequest struct {
	// Fields compatible with both extsdk/channelkit.SendCardParams and internal/channelkit.OutboundParams.
	DeliveryID        string                 `json:"delivery_id,omitempty"`
	ThreadKey         string                 `json:"thread_key,omitempty"`
	ChannelID         string                 `json:"channel_id,omitempty"`
	Target            string                 `json:"target,omitempty"`
	Text              string                 `json:"text,omitempty"`
	Card              *extsdk.AbstractCardIR `json:"card,omitempty"`
	ReplyTo           string                 `json:"reply_to,omitempty"`
	UpdateMessageID   string                 `json:"update_message_id,omitempty"`
	ExternalMessageID string                 `json:"external_message_id,omitempty"`
	Update            bool                   `json:"update,omitempty"`
	DryRun            *bool                  `json:"dry_run,omitempty"`
	EndpointURL       string                 `json:"endpoint_url,omitempty"`
	Metadata          map[string]string      `json:"metadata,omitempty"`
	// Secrets carries transient per-call credentials ONLY; wiped immediately after use.
	Secrets map[string]string `json:"secrets,omitempty"`
}

type channelRenderRequest struct {
	Card *extsdk.AbstractCardIR `json:"card"`
}

type channelSendResponse struct {
	OK                bool                                 `json:"ok"`
	Slug              string                               `json:"slug"`
	Adapter           string                               `json:"adapter"`
	ExternalMessageID string                               `json:"external_message_id"`
	DeliveryID        string                               `json:"delivery_id,omitempty"`
	DryRun            bool                                 `json:"dry_run,omitempty"`
	Updated           bool                                 `json:"updated,omitempty"`
	HTTPStatus        int                                  `json:"http_status,omitempty"`
	Rendered          *internalchannelkit.RenderCardResult `json:"rendered,omitempty"`
}

// NewChannelSlot builds an isolated ChannelSlot for one official IM channel adapter.
func NewChannelSlot(spec ChannelSpec, cfg WorkerConfig, slotToken string) (*ChannelSlot, error) {
	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = Version
	}
	manifest, err := BuildChannelManifest(spec, ver, cfg.Transport, cfg.Endpoint, cfg.SocketPath)
	if err != nil {
		return nil, err
	}

	httpTimeout := cfg.HTTPTimeout
	if httpTimeout <= 0 {
		httpTimeout = DefaultHTTPTimeout
	}
	egressCopy := slices.Clone(spec.EgressDomains)
	httpClient := netsec.NewHardenedHTTPClient(netsec.DialOptions{
		AllowPrivate: cfg.AllowPrivateHTTP,
		AllowDomains: egressCopy,
	}, httpTimeout)
	if cfg.HTTPTransport != nil {
		httpClient.Transport = cfg.HTTPTransport
	}

	wireCfg := wireclient.DefaultConfig(spec.Slug, ver)
	wireCfg.Transport = cfg.Transport
	wireCfg.Endpoint = cfg.Endpoint
	wireCfg.SocketPath = cfg.SocketPath
	wireCfg.Token = slotToken
	wireCfg.Manifest = manifest
	wireCfg.Capabilities = slices.Clone(manifest.Provides)
	wireCfg.Metadata = map[string]string{
		"worker":  "fdbase-channel-worker",
		"driver":  spec.Driver,
		"runtime": "multiplex",
	}
	if cfg.DialerFactory != nil {
		wireCfg.Dialer = cfg.DialerFactory(spec.Slug)
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	client := wireclient.New(wireCfg)
	slot := &ChannelSlot{
		Spec:          spec,
		Manifest:      manifest,
		WireConfig:    wireCfg,
		Client:        client,
		HTTPClient:    httpClient,
		EgressDomains: egressCopy,
		DryRun:        cfg.DryRun,
		now:           nowFn,
		logger:        logger.With("plugin_slug", spec.Slug, "driver", spec.Driver),
	}
	slot.registerHandlers()
	return slot, nil
}

func (s *ChannelSlot) registerHandlers() {
	s.Client.HandleHealth(func(ctx context.Context) extsdk.HealthStatus {
		state := "ready"
		healthy := true
		if s.closed.Load() {
			state = "stopped"
			healthy = false
		}
		return extsdk.HealthStatus{
			Healthy:   healthy,
			State:     state,
			Message:   fmt.Sprintf("%s isolated slot %s", s.Spec.Slug, state),
			CheckedAt: s.now(),
			Details: map[string]string{
				"slug":             s.Spec.Slug,
				"driver":           s.Spec.Driver,
				"worker_mode":      "multiplex",
				"egress_domains":   strings.Join(s.EgressDomains, ","),
				"dry_run":          strconv.FormatBool(s.DryRun),
				"requests_handled": strconv.FormatInt(s.requests.Load(), 10),
				"persistent_state": "none",
			},
		}
	})

	s.Client.HandleMethod(MethodChannelRenderCard, s.handleRenderCard)
	s.Client.HandleMethod(MethodChannelSendCard, func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
		return s.handleSendOrUpdate(ctx, raw, false)
	})
	s.Client.HandleMethod(MethodChannelOutbound, func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
		return s.handleSendOrUpdate(ctx, raw, false)
	})
	s.Client.HandleMethod(MethodChannelUpdateCard, func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
		return s.handleSendOrUpdate(ctx, raw, true)
	})
	s.Client.HandleMethod(MethodChannelUpdate, func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
		return s.handleSendOrUpdate(ctx, raw, true)
	})
	s.Client.HandleHTTP(s.handleWebhookInvoke)
	// Fallback handler if rpc.cancel is dispatched directly in unit tests; live sessions cancel natively in wireclient.
	s.Client.HandleMethod(wireclient.MethodRPCCancel, func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
		var p wireclient.CancelParams
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p)
		}
		return json.Marshal(map[string]any{"canceled": true, "id": p.ID})
	})
}

func (s *ChannelSlot) handleRenderCard(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
	s.requests.Add(1)
	var req channelRenderRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "invalid channel.render_card params: " + err.Error()}
	}
	if req.Card == nil {
		// Also accept bare AbstractCardIR JSON directly.
		var direct extsdk.AbstractCardIR
		if err := json.Unmarshal(raw, &direct); err == nil && (direct.Title != "" || direct.FallbackText != "" || len(direct.Actions) > 0) {
			req.Card = &direct
		}
	}
	rendered, err := RenderChannelCard(s.Spec, req.Card)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
	}
	return json.Marshal(rendered)
}

func (s *ChannelSlot) handleSendOrUpdate(ctx context.Context, raw json.RawMessage, forceUpdate bool) (json.RawMessage, error) {
	s.requests.Add(1)
	var req channelSendRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "invalid channel delivery params: " + err.Error()}
	}
	// Ensure transient per-call secrets are wiped before returning.
	defer clear(req.Secrets)
	defer clear(req.Metadata)

	isUpdate := forceUpdate || req.Update
	targetMsgID := strings.TrimSpace(req.ExternalMessageID)
	if targetMsgID == "" {
		targetMsgID = strings.TrimSpace(req.UpdateMessageID)
	}
	if isUpdate && targetMsgID == "" {
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("%s: update requires non-empty external_message_id or update_message_id", s.Spec.Slug),
		}
	}

	var rendered *internalchannelkit.RenderCardResult
	if req.Card != nil {
		var err error
		rendered, err = RenderChannelCard(s.Spec, req.Card)
		if err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
		}
	} else if strings.TrimSpace(req.Text) == "" {
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("%s: delivery requires card or non-empty text", s.Spec.Slug),
		}
	}

	transientSecrets := collectTransientSecrets(ctx, s.Client, req.Secrets, req.Metadata)
	defer clear(transientSecrets)
	secretValues := mapValues(transientSecrets)

	effectiveDryRun := internalchannelkit.EffectiveDryRun(req.DryRun, s.DryRun)
	if effectiveDryRun || strings.TrimSpace(req.EndpointURL) == "" {
		msgID := targetMsgID
		if msgID == "" {
			msgID = deterministicMessageID(s.Spec.Driver, req.ThreadKey, req.ChannelID, req.Target, req.DeliveryID, s.now())
		}
		return json.Marshal(channelSendResponse{
			OK:                true,
			Slug:              s.Spec.Slug,
			Adapter:           s.Spec.Driver,
			ExternalMessageID: msgID,
			DeliveryID:        req.DeliveryID,
			DryRun:            effectiveDryRun,
			Updated:           isUpdate,
			HTTPStatus:        http.StatusOK,
			Rendered:          rendered,
		})
	}

	// Enforce this slot's strict egressDomains before issuing any upstream HTTP request.
	validatedURL, err := netsecutil.ValidateBaseURL(req.EndpointURL, s.AllowPrivate(), s.EgressDomains, s.Spec.Slug+" endpoint_url")
	if err != nil {
		return nil, errors.New(netsecutil.ScrubSecrets(err.Error(), secretValues...))
	}

	bodyPayload, err := json.Marshal(map[string]any{
		"driver":              s.Spec.Driver,
		"thread_key":          req.ThreadKey,
		"channel_id":          req.ChannelID,
		"target":              req.Target,
		"text":                req.Text,
		"external_message_id": targetMsgID,
		"updated":             isUpdate,
		"rendered":            rendered,
	})
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, validatedURL, bytes.NewReader(bodyPayload))
	if err != nil {
		return nil, errors.New(netsecutil.ScrubSecrets(err.Error(), secretValues...))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if bearer := firstNonEmpty(transientSecrets["bot_token"], transientSecrets["access_token"], transientSecrets["token"]); bearer != "" {
		httpReq.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := s.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, errors.New(netsecutil.ScrubSecrets(err.Error(), secretValues...))
	}
	defer resp.Body.Close()

	respBytes, err := netsecutil.ReadBoundedBody(resp.Body, 1<<20)
	if err != nil {
		return nil, errors.New(netsecutil.ScrubSecrets(err.Error(), secretValues...))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := netsecutil.ScrubSecrets(string(respBytes), secretValues...)
		return nil, fmt.Errorf("%s upstream HTTP %d: %s", s.Spec.Slug, resp.StatusCode, snippet)
	}

	msgID := targetMsgID
	if msgID == "" {
		var upstream struct {
			ExternalMessageID string `json:"external_message_id"`
			MessageID         string `json:"message_id"`
			TS                string `json:"ts"`
		}
		if json.Unmarshal(respBytes, &upstream) == nil {
			msgID = firstNonEmpty(upstream.ExternalMessageID, upstream.MessageID, upstream.TS)
		}
		if msgID == "" {
			msgID = deterministicMessageID(s.Spec.Driver, req.ThreadKey, req.ChannelID, req.Target, req.DeliveryID, s.now())
		}
	}

	return json.Marshal(channelSendResponse{
		OK:                true,
		Slug:              s.Spec.Slug,
		Adapter:           s.Spec.Driver,
		ExternalMessageID: msgID,
		DeliveryID:        req.DeliveryID,
		DryRun:            false,
		Updated:           isUpdate,
		HTTPStatus:        resp.StatusCode,
		Rendered:          rendered,
	})
}

func (s *ChannelSlot) handleWebhookInvoke(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	s.requests.Add(1)
	// Fail-closed: NEVER trust raw plaintext secrets or tenant IDs from inbound HTTP headers.
	// Require a host-authenticated Principal.OrgID and resolve the verification secret strictly
	// from host.vault.get scoped to (req.Principal.OrgID, req.Principal.SpaceSlug).
	orgID := strings.TrimSpace(req.Principal.OrgID)
	if orgID == "" {
		return wireclient.JSONResponse(http.StatusUnauthorized, map[string]any{
			"ok":    false,
			"error": "webhook rejected: authenticated principal org_id is required",
		}), nil
	}
	spaceID := strings.TrimSpace(req.Principal.SpaceSlug)
	vaultKey := strings.TrimSpace(internalchannelkit.HeaderCI(req.Headers, "X-FDBase-Vault-Webhook-Key"))
	runToken := strings.TrimSpace(internalchannelkit.HeaderCI(req.Headers, "X-FDBase-Run-Token"))

	var secret string
	if vaultKey != "" && s.Client != nil {
		res, err := s.Client.HostVaultGet(ctx, extsdk.WireHostVaultParams{
			RunToken: runToken,
			OrgID:    orgID,
			SpaceID:  spaceID,
			Key:      vaultKey,
		})
		if err == nil && res != nil && res.Found {
			secret = res.Value
		}
	}
	res, err := VerifyChannelWebhook(s.Spec, req, secret, s.now())
	scrubbedErr := err
	if err != nil {
		scrubbedErr = errors.New(netsecutil.ScrubSecrets(err.Error(), secret))
	}
	secret = ""
	if scrubbedErr != nil {
		return wireclient.HTTPInvokeResult{}, scrubbedErr
	}
	return res, nil
}

// AllowPrivate reports whether this slot permits private HTTP targets (test-only hook; always false in production).
func (s *ChannelSlot) AllowPrivate() bool {
	if s.HTTPClient == nil {
		return false
	}
	// Production slots always construct netsec.NewHardenedHTTPClient with AllowPrivate=false.
	return false
}

// Close terminates this slot's wire client and closes idle HTTP connections.
func (s *ChannelSlot) Close() error {
	s.closed.Store(true)
	var firstErr error
	if s.Client != nil {
		if err := s.Client.Close(); err != nil {
			firstErr = err
		}
	}
	if s.HTTPClient != nil {
		s.HTTPClient.CloseIdleConnections()
	}
	return firstErr
}

// MultiplexWorker hosts 1..10 isolated ChannelSlots in a single lightweight UID 10002 process.
type MultiplexWorker struct {
	cfg    WorkerConfig
	slots  []*ChannelSlot
	bySlug map[string]*ChannelSlot
	logger *slog.Logger
}

// NewMultiplexWorker validates cfg and builds isolated slots for every selected channel plugin.
func NewMultiplexWorker(cfg WorkerConfig) (*MultiplexWorker, error) {
	if err := validateTransport(cfg.Transport); err != nil {
		return nil, err
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = DefaultShutdownTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	specs, err := SelectChannelSpecs(cfg.Plugins)
	if err != nil {
		return nil, err
	}
	perSlugTokens, err := ParseTokensJSON(cfg.TokensJSON)
	if err != nil {
		return nil, err
	}
	for slug := range perSlugTokens {
		if _, ok := LookupChannelSpec(slug); !ok {
			return nil, fmt.Errorf("channel-worker: unknown slug %q in --tokens-json", slug)
		}
	}

	slots := make([]*ChannelSlot, 0, len(specs))
	bySlug := make(map[string]*ChannelSlot, len(specs))
	for _, spec := range specs {
		tok := strings.TrimSpace(cfg.Token)
		if override, ok := perSlugTokens[spec.Slug]; ok && override != "" {
			tok = override
		}
		slot, err := NewChannelSlot(spec, cfg, tok)
		if err != nil {
			for _, created := range slots {
				_ = created.Close()
			}
			return nil, err
		}
		slots = append(slots, slot)
		bySlug[spec.Slug] = slot
	}

	return &MultiplexWorker{
		cfg:    cfg,
		slots:  slots,
		bySlug: bySlug,
		logger: cfg.Logger,
	}, nil
}

// Slots returns a shallow copy of all configured ChannelSlots in deterministic order.
func (w *MultiplexWorker) Slots() []*ChannelSlot {
	return slices.Clone(w.slots)
}

// Slot returns the isolated ChannelSlot for slug, if selected.
func (w *MultiplexWorker) Slot(slug string) (*ChannelSlot, bool) {
	s, ok := w.bySlug[slug]
	return s, ok
}

// Close closes every slot immediately.
func (w *MultiplexWorker) Close() error {
	var firstErr error
	for _, slot := range w.slots {
		if err := slot.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Run starts every ChannelSlot concurrently and gracefully drains all active goroutines
// within cfg.ShutdownTimeout when ctx is canceled or a fatal slot error occurs.
func (w *MultiplexWorker) Run(ctx context.Context) error {
	if len(w.slots) == 0 {
		return errors.New("channel-worker: no channel slots configured")
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)

	for _, slot := range w.slots {
		wg.Add(1)
		go func(sl *ChannelSlot) {
			defer wg.Done()
			err := sl.Client.Run(runCtx)
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
				errMu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %s", sl.Spec.Slug, netsecutil.ScrubSecrets(err.Error(), sl.WireConfig.Token))
				}
				errMu.Unlock()
				cancel()
			}
		}(slot)
	}

	<-runCtx.Done()
	cancel()
	_ = w.Close()

	drained := make(chan struct{})
	go func() {
		wg.Wait()
		close(drained)
	}()

	timer := time.NewTimer(w.cfg.ShutdownTimeout)
	defer timer.Stop()

	select {
	case <-drained:
	case <-timer.C:
		return fmt.Errorf("channel-worker: graceful drain timed out after %s", w.cfg.ShutdownTimeout)
	}

	errMu.Lock()
	defer errMu.Unlock()
	return firstErr
}

func validateTransport(transport string) error {
	switch strings.TrimSpace(transport) {
	case wireenv.TransportUnixSocket, wireenv.TransportReverseWS, wireenv.TransportStreamableHTTP:
		return nil
	default:
		return fmt.Errorf("channel-worker: unsupported transport %q (expected unix_socket | reverse_ws | streamable_http)", transport)
	}
}

func collectTransientSecrets(ctx context.Context, client *wireclient.Client, direct map[string]string, meta map[string]string) map[string]string {
	out := make(map[string]string, len(direct)+2)
	for k, v := range direct {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			out[k] = trimmed
		}
	}
	if len(meta) == 0 {
		return out
	}
	for _, key := range []string{"bot_token", "access_token", "token", "webhook_secret", "app_secret"} {
		if _, exists := out[key]; !exists {
			if v := strings.TrimSpace(meta[key]); v != "" {
				out[key] = v
			}
		}
	}
	// Optional transient lookup from host.vault.get when vault_key is specified in per-call metadata.
	if vaultKey := strings.TrimSpace(meta["vault_key"]); vaultKey != "" && client != nil {
		res, err := client.HostVaultGet(ctx, extsdk.WireHostVaultParams{
			RunToken: strings.TrimSpace(meta["run_token"]),
			OrgID:    strings.TrimSpace(meta["org_id"]),
			SpaceID:  strings.TrimSpace(meta["space_id"]),
			Key:      vaultKey,
		})
		if err == nil && res != nil && res.Found && strings.TrimSpace(res.Value) != "" {
			out["token"] = strings.TrimSpace(res.Value)
		}
	}
	return out
}

func mapValues(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	vals := make([]string, 0, len(m))
	for _, v := range m {
		if v != "" {
			vals = append(vals, v)
		}
	}
	return vals
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func deterministicMessageID(driver, threadKey, channelID, target, deliveryID string, now time.Time) string {
	h := sha256.New()
	h.Write([]byte(driver))
	h.Write([]byte("|"))
	h.Write([]byte(threadKey))
	h.Write([]byte("|"))
	h.Write([]byte(channelID))
	h.Write([]byte("|"))
	h.Write([]byte(target))
	h.Write([]byte("|"))
	h.Write([]byte(deliveryID))
	h.Write([]byte("|"))
	h.Write([]byte(strconv.FormatInt(now.UnixNano(), 10)))
	return driver + "_" + hex.EncodeToString(h.Sum(nil))[:16]
}
