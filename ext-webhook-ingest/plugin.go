package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultPluginSlug        = "ext-webhook-ingest"
	defaultWebhookListenAddr = "127.0.0.1:18096"
	defaultControlPlaneURL   = "http://127.0.0.1:8080"

	ToolStatus            = "webhook_ingest.status"
	ToolListDeviceCards   = "webhook_ingest.list_device_cards"
	ToolVerifyDeviceCard  = "webhook_ingest.verify_device_card"
	ToolIngestTestPayload = "webhook_ingest.ingest_test_payload"
)

// Config configures the ext-webhook-ingest sidecar plugin.
type Config struct {
	Slug                     string
	Version                  string
	Transport                string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint                 string
	SocketPath               string
	Token                    string
	HeartbeatInterval        time.Duration
	WebhookEnabled           bool
	WebhookListenAddr        string
	RequireAuth              bool
	HMACSecret               string
	BearerToken              string
	ReplayWindowSeconds      int
	ControlPlaneBaseURL      string
	ControlPlaneAPIToken     string
	AllowedEgressDomains     []string
	AllowTestLoopback        bool
	DefaultSpaceID           string
	DefaultSpaceSlug         string
	MaxJSONBytes             int64
	MaxAudioBytes            int64
	DedupCacheSize           int
	DeviceCardsDir           string
	DeviceCardTrustedPubKeys []string
	ControlPlane             ControlPlaneClient
	Now                      func() time.Time
	Dialer                   func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin runs the ext/wire v2 sidecar client alongside the optional standalone webhook HTTP receiver.
type Plugin struct {
	cfg       Config
	manifest  *extsdk.ManifestV2
	client    *wireclient.Client
	cards     *DeviceCardRegistry
	ingest    *IngestService
	now       func() time.Time
	closeOnce sync.Once
	httpMu    sync.Mutex
	httpSrv   *http.Server
	boundAddr string
}

// NewPlugin validates the embedded manifest, loads Tier 1 device cards, initializes the SSRF-hardened
// control plane client, and wires ext/wire v2 tools & HTTP invoke handlers.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded webhook-ingest manifest: %w", err)
	}
	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportReverseWS)
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.ReplayWindowSeconds <= 0 {
		cfg.ReplayWindowSeconds = defaultReplayWindowSeconds
	}
	if cfg.MaxJSONBytes <= 0 || cfg.MaxJSONBytes > hardMaxJSONBytes {
		cfg.MaxJSONBytes = defaultMaxJSONBytes
	}
	if cfg.MaxAudioBytes <= 0 || cfg.MaxAudioBytes > hardMaxAudioBytes {
		cfg.MaxAudioBytes = defaultMaxAudioBytes
	}
	if cfg.DedupCacheSize <= 0 {
		cfg.DedupCacheSize = defaultDedupCacheSize
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	cards, err := NewDeviceCardRegistry(cfg.DeviceCardsDir, cfg.DeviceCardTrustedPubKeys)
	if err != nil {
		return nil, err
	}

	cpClient := cfg.ControlPlane
	if cpClient == nil && strings.TrimSpace(cfg.ControlPlaneBaseURL) != "" {
		cpToken := firstNonEmptyStr(cfg.ControlPlaneAPIToken, cfg.Token)
		c, cpErr := NewHTTPControlPlaneClient(cfg.ControlPlaneBaseURL, cpToken, cfg.AllowedEgressDomains, cfg.AllowTestLoopback, defaultOutboundTimeout)
		if cpErr != nil {
			return nil, fmt.Errorf("init control plane client: %w", cpErr)
		}
		cpClient = c
	}

	secrets := []string{cfg.Token, cfg.HMACSecret, cfg.BearerToken, cfg.ControlPlaneAPIToken}
	ingest := NewIngestService(IngestServiceConfig{
		PluginSlug:          cfg.Slug,
		Version:             cfg.Version,
		Auth:                AuthConfig{RequireAuth: cfg.RequireAuth, HMACSecret: cfg.HMACSecret, BearerToken: cfg.BearerToken, ReplayWindowSeconds: cfg.ReplayWindowSeconds},
		AllowedEgressDomain: cfg.AllowedEgressDomains,
		DefaultSpaceID:      cfg.DefaultSpaceID,
		DefaultSpaceSlug:    cfg.DefaultSpaceSlug,
		MaxJSONBytes:        cfg.MaxJSONBytes,
		MaxAudioBytes:       cfg.MaxAudioBytes,
		DedupCacheSize:      cfg.DedupCacheSize,
		ControlPlane:        cpClient,
		Cards:               cards,
		Now:                 cfg.Now,
		SecretsToScrub:      secrets,
	})

	mCopy := *m
	mCopy.Slug = cfg.Slug
	mCopy.Version = cfg.Version
	switch cfg.Transport {
	case string(extsdk.TransportUnixSocket):
		mCopy.Runtime.Transport = extsdk.TransportUnixSocket
		mCopy.Runtime.Endpoint = ""
	case string(extsdk.TransportStreamableHTTP):
		mCopy.Runtime.Transport = extsdk.TransportStreamableHTTP
		if cfg.Endpoint != "" {
			mCopy.Runtime.Endpoint = cfg.Endpoint
		}
	default:
		mCopy.Runtime.Transport = extsdk.TransportReverseWS
		if cfg.Endpoint != "" {
			mCopy.Runtime.Endpoint = cfg.Endpoint
		}
	}

	p := &Plugin{
		cfg:      cfg,
		manifest: &mCopy,
		cards:    cards,
		ingest:   ingest,
		now:      cfg.Now,
	}

	p.client = wireclient.New(wireclient.Config{
		Slug:              cfg.Slug,
		Version:           cfg.Version,
		Transport:         cfg.Transport,
		Endpoint:          cfg.Endpoint,
		SocketPath:        cfg.SocketPath,
		Token:             cfg.Token,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Manifest:          &mCopy,
		Capabilities: []string{
			"cap.voice.webhook_ingest/v1",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    cfg.Dialer,
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		st := p.ingest.Stats()
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("ext-webhook-ingest ready (cards=%d received=%d dedup=%d)", p.cards.Count(), st.ReceivedTotal, st.DeduplicatedTotal),
			CheckedAt: p.now().UTC(),
			Details: map[string]string{
				"slug":         p.cfg.Slug,
				"version":      p.cfg.Version,
				"device_cards": fmt.Sprintf("%d", p.cards.Count()),
				"require_auth": fmt.Sprintf("%t", p.cfg.RequireAuth),
			},
		}
	}).HandleTools(WebhookIngestToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

	return p, nil
}

// WebhookIngestToolSpecs returns the 4 standardized ext/wire v2 tools exposed by ext-webhook-ingest.
func WebhookIngestToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultPluginSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolStatus,
			Title:          "Get Webhook Ingest Status",
			Description:    "Return runtime status, listener address, non-secret auth configuration, loaded Tier 1 device cards count, and ingestion metrics.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:           ToolListDeviceCards,
			Title:          "List Tier 1 Declarative Device Cards",
			Description:    "List all loaded Tier 1 pure JSON device cards (including omi-ble-v1) with BLE GATT UUIDs, audio codecs, webhook mappings, and Ed25519 signature status.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:           ToolVerifyDeviceCard,
			Title:          "Verify Tier 1 Device Card Ed25519 Signature",
			Description:    "Validate a Tier 1 device card schema and verify its Ed25519 signature over canonical JSON.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"card_id":           map[string]any{"type": "string", "description": "Loaded device card ID (e.g. omi-ble-v1)."},
					"card_json":         map[string]any{"type": "object", "description": "Optional inline Tier 1 device card JSON object to verify."},
					"public_key":        map[string]any{"type": "string", "description": "Optional 32-byte Ed25519 public key (hex or base64) to verify against."},
				},
			},
		},
		{
			Name:           ToolIngestTestPayload,
			Title:          "Test Webhook Ingestion Pipeline",
			Description:    "Parse and normalize a sample Omi memory, Omi transcript, generic transcript, or base64 WAV payload (computing SHA-256 and env32:v1 fingerprint) with optional live Step 2 control-plane delivery.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"kind", "payload"},
				"properties": map[string]any{
					"kind": map[string]any{
						"type": "string",
						"enum": []string{"omi_memory", "omi_transcript", "generic_transcript", "generic_audio_wav"},
					},
					"payload": map[string]any{
						"type":        "object",
						"description": "Webhook JSON payload (or {audio_base64, session_id, device_id, title} for generic_audio_wav).",
					},
					"dry_run": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "When true (default), parses and computes SHA-256/env32:v1 without calling the remote FDBase control plane.",
					},
				},
			},
		},
	}
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	secrets := []string{p.cfg.Token, p.cfg.HMACSecret, p.cfg.BearerToken, p.cfg.ControlPlaneAPIToken}
	switch inv.ToolName {
	case ToolStatus:
		out := p.statusResponse()
		data, _ := json.Marshal(out)
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("ext-webhook-ingest ready (device_cards=%d, require_auth=%t)", p.cards.Count(), p.cfg.RequireAuth),
			Data:    data,
		}, nil

	case ToolListDeviceCards:
		out := map[string]any{
			"count": p.cards.Count(),
			"cards": p.cards.List(),
		}
		data, _ := json.Marshal(out)
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("Loaded %d Tier 1 declarative device card(s).", p.cards.Count()),
			Data:    data,
		}, nil

	case ToolVerifyDeviceCard:
		var in struct {
			CardID    string          `json:"card_id"`
			CardJSON  json.RawMessage `json:"card_json"`
			PublicKey string          `json:"public_key"`
		}
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: ScrubSecrets(err.Error(), secrets...)}
			}
		}
		var explicitKey ed25519.PublicKey
		if strings.TrimSpace(in.PublicKey) != "" {
			k, err := ParseEd25519PublicKey(in.PublicKey)
			if err != nil {
				return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
			}
			explicitKey = k
		}
		var ver *DeviceCardVerification
		if len(bytes.TrimSpace(in.CardJSON)) > 0 && string(bytes.TrimSpace(in.CardJSON)) != "null" {
			ver = p.cards.VerifyRaw(in.CardJSON, explicitKey)
		} else {
			cardID := strings.TrimSpace(in.CardID)
			if cardID == "" {
				cardID = "omi-ble-v1"
			}
			var err error
			ver, err = p.cards.VerifyByID(cardID, explicitKey)
			if err != nil {
				return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
			}
		}
		data, _ := json.Marshal(ver)
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("Device card %s verification status: %s (valid=%t)", ver.CardID, ver.Status, ver.Valid),
			Data:    data,
		}, nil

	case ToolIngestTestPayload:
		var in struct {
			Kind    string          `json:"kind"`
			Payload json.RawMessage `json:"payload"`
			DryRun  *bool           `json:"dry_run"`
		}
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: ScrubSecrets(err.Error(), secrets...)}
		}
		dryRun := true
		if in.DryRun != nil {
			dryRun = *in.DryRun
		}
		rawPayload := bytes.TrimSpace(in.Payload)
		if len(rawPayload) == 0 {
			return &extsdk.ToolResult{Content: "payload is required", IsError: true}, nil
		}
		if int64(len(rawPayload)) > p.cfg.MaxJSONBytes {
			return &extsdk.ToolResult{Content: fmt.Sprintf("payload exceeds max_json_bytes (%d)", p.cfg.MaxJSONBytes), IsError: true}, nil
		}
		payloadSHA := ComputeSHA256Hex(rawPayload)
		var (
			receipt *IngestReceipt
			err     error
		)
		switch strings.ToLower(strings.TrimSpace(in.Kind)) {
		case "omi_memory":
			var pl OmiMemoryPayload
			if err = json.Unmarshal(rawPayload, &pl); err == nil {
				receipt, _, err = p.ingest.IngestOmiMemory(ctx, pl, pl.DeliveryID, payloadSHA, dryRun)
			}
		case "omi_transcript":
			var pl OmiTranscriptPayload
			if err = json.Unmarshal(rawPayload, &pl); err == nil {
				receipt, _, err = p.ingest.IngestOmiTranscript(ctx, pl, pl.DeliveryID, payloadSHA, dryRun)
			}
		case "generic_transcript":
			var pl GenericTranscriptPayload
			if err = json.Unmarshal(rawPayload, &pl); err == nil {
				receipt, _, err = p.ingest.IngestGenericTranscript(ctx, pl, pl.DeliveryID, payloadSHA, dryRun)
			}
		case "generic_audio_wav":
			var pl struct {
				AudioBase64   string `json:"audio_base64"`
				DeliveryID    string `json:"delivery_id"`
				SessionID     string `json:"session_id"`
				SpaceID       string `json:"space_id"`
				SpaceSlug     string `json:"space_slug"`
				DeviceID      string `json:"device_id"`
				SourceType    string `json:"source_type"`
				ChannelLayout string `json:"channel_layout"`
				Title         string `json:"title"`
				Finalize      *bool  `json:"finalize"`
			}
			if err = json.Unmarshal(rawPayload, &pl); err == nil {
				var audioBytes []byte
				audioBytes, err = base64.StdEncoding.DecodeString(strings.TrimSpace(pl.AudioBase64))
				if err == nil {
					finalize := true
					if pl.Finalize != nil {
						finalize = *pl.Finalize
					}
					audioSHA := ComputeSHA256Hex(audioBytes)
					receipt, _, err = p.ingest.IngestGenericAudio(ctx, GenericAudioInput{
						DeliveryID:    pl.DeliveryID,
						SessionID:     pl.SessionID,
						SpaceID:       pl.SpaceID,
						SpaceSlug:     pl.SpaceSlug,
						DeviceID:      pl.DeviceID,
						SourceType:    pl.SourceType,
						ChannelLayout: pl.ChannelLayout,
						Title:         pl.Title,
						Finalize:      finalize,
						AudioBytes:    audioBytes,
					}, pl.DeliveryID, audioSHA, dryRun)
				}
			}
		default:
			return &extsdk.ToolResult{Content: fmt.Sprintf("unsupported test payload kind %q", in.Kind), IsError: true}, nil
		}
		if err != nil {
			return &extsdk.ToolResult{Content: ScrubSecrets(err.Error(), secrets...), IsError: true}, nil
		}
		data, _ := json.Marshal(receipt)
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("Ingested %s payload (session=%s, segments=%d, dry_run=%t)", in.Kind, receipt.CaptureSessionID, receipt.SegmentsAccepted, receipt.DryRun),
			Data:    data,
		}, nil

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown tool %q", inv.ToolName)}
	}
}

func (p *Plugin) statusResponse() map[string]any {
	p.httpMu.Lock()
	bound := p.boundAddr
	p.httpMu.Unlock()
	if bound == "" {
		bound = p.cfg.WebhookListenAddr
	}
	return map[string]any{
		"plugin":                p.cfg.Slug,
		"version":               p.cfg.Version,
		"healthy":               true,
		"webhook_enabled":       p.cfg.WebhookEnabled,
		"webhook_listen_addr":   bound,
		"require_auth":          p.cfg.RequireAuth,
		"hmac_configured":       strings.TrimSpace(p.cfg.HMACSecret) != "",
		"bearer_configured":     strings.TrimSpace(p.cfg.BearerToken) != "",
		"replay_window_seconds": p.cfg.ReplayWindowSeconds,
		"max_json_bytes":        p.cfg.MaxJSONBytes,
		"max_audio_bytes":       p.cfg.MaxAudioBytes,
		"device_cards_loaded":   p.cards.Count(),
		"stats":                 p.ingest.Stats(),
	}
}

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	path := strings.TrimSpace(req.Path)
	if path == "" {
		path = "/healthz"
	}
	path = strings.TrimPrefix(path, "/api/v1/ext/routes/"+p.cfg.Slug)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	switch {
	case (path == "/status") && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusOK, p.statusResponse()), nil
	case (path == "/device-cards") && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count": p.cards.Count(),
			"cards": p.cards.List(),
		}), nil
	}

	// Forward healthz and webhook paths directly through the hardened webhook HTTP mux.
	target := path
	if strings.TrimSpace(req.Query) != "" {
		target += "?" + req.Query
	}
	httpReq := httptest.NewRequest(method, target, bytes.NewReader(req.Body)).WithContext(ctx)
	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	p.ingest.Handler().ServeHTTP(rec, httpReq)
	resp := rec.Result()
	defer resp.Body.Close()
	hdrs := map[string]string{
		"Content-Type": resp.Header.Get("Content-Type"),
	}
	return wireclient.HTTPInvokeResult{
		StatusCode: resp.StatusCode,
		Headers:    hdrs,
		Body:       json.RawMessage(rec.Body.Bytes()),
	}, nil
}

// WebhookHandler returns the inbound HTTP handler (useful for tests and custom embedding).
func (p *Plugin) WebhookHandler() http.Handler {
	return p.ingest.Handler()
}

// Run starts the standalone inbound HTTP webhook listener (when enabled) and runs the ext/wire v2 client
// until ctx is cancelled.
func (p *Plugin) Run(ctx context.Context) error {
	var (
		httpErrCh = make(chan error, 1)
		srv       *http.Server
	)
	if p.cfg.WebhookEnabled && strings.TrimSpace(p.cfg.WebhookListenAddr) != "" {
		ln, err := net.Listen("tcp", p.cfg.WebhookListenAddr)
		if err != nil {
			return fmt.Errorf("listen webhook HTTP on %s: %w", p.cfg.WebhookListenAddr, err)
		}
		srv = &http.Server{
			Handler:           p.ingest.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		p.httpMu.Lock()
		p.httpSrv = srv
		p.boundAddr = ln.Addr().String()
		p.httpMu.Unlock()

		slog.Info("ext-webhook-ingest HTTP receiver listening",
			"addr", ln.Addr().String(),
			"require_auth", p.cfg.RequireAuth,
			"device_cards", p.cards.Count(),
		)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				httpErrCh <- err
			}
			close(httpErrCh)
		}()
	}

	wireCtx, cancelWire := context.WithCancel(ctx)
	defer cancelWire()

	wireErrCh := make(chan error, 1)
	go func() {
		wireErrCh <- p.client.Run(wireCtx)
	}()

	var runErr error
	select {
	case err := <-wireErrCh:
		runErr = err
	case err := <-httpErrCh:
		if err != nil {
			runErr = err
			cancelWire()
			<-wireErrCh
		}
	case <-ctx.Done():
		runErr = ctx.Err()
		cancelWire()
		<-wireErrCh
	}

	if srv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(shutCtx)
		cancel()
	}
	return runErr
}

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

// Close releases resources idempotently.
func (p *Plugin) Close() {
	p.closeOnce.Do(func() {
		if p.client != nil {
			_ = p.client.Close()
		}
		p.httpMu.Lock()
		srv := p.httpSrv
		p.httpMu.Unlock()
		if srv != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = srv.Shutdown(shutCtx)
			cancel()
		}
	})
}
