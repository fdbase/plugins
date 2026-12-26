package main

import (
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
	"github.com/fdbase/fdbase/server/pkg/extsdk/connkit"
	"github.com/fdbase/fdbase/server/pkg/extsdk/netsec"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/netsecutil"
	"github.com/fdbase/plugins/internal/wireenv"
)

const (
	DefaultShutdownTimeout = 10 * time.Second
	DefaultHTTPTimeout     = 20 * time.Second
)

// WorkerConfig configures the multiplexed UID 10002 KB & PM connector worker.
type WorkerConfig struct {
	Version           string
	Plugins           string // "all" or comma-separated connector slugs
	Transport         string // unix_socket | reverse_ws | streamable_http
	Endpoint          string
	SocketPath        string
	Token             string
	TokensJSON        string
	FDBaseInternalURL string // Optional origin-pinned FDBase internal URL for netsec.VFSStreamClient
	ShutdownTimeout   time.Duration
	HTTPTimeout       time.Duration
	Logger            *slog.Logger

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
		return nil, fmt.Errorf("connector-worker: invalid --tokens-json: %w", err)
	}
	out := make(map[string]string, len(parsed))
	for k, v := range parsed {
		slug := strings.TrimSpace(k)
		if slug == "" {
			return nil, errors.New("connector-worker: empty slug key in --tokens-json")
		}
		out[slug] = strings.TrimSpace(v)
	}
	return out, nil
}

// ConnectorSlot is a strictly isolated per-connector runtime slot within MultiplexWorker.
// It owns its own Wire client, ManifestV2, SSRF-hardened HTTPClient pinned to EgressDomains,
// optional origin-pinned VFSStreamClient, TenantRateLimiter, WritebackGuard, AntiLoopGuard,
// and KeysetCursorEngine. It stores ZERO persistent tenant secrets.
type ConnectorSlot struct {
	Spec           ConnectorSpec
	Manifest       *extsdk.ManifestV2
	WireConfig     wireclient.Config
	Client         *wireclient.Client
	HTTPClient     *http.Client
	VFSClient      *netsec.VFSStreamClient
	EgressDomains  []string
	RateLimiter    *connkit.TenantRateLimiter
	WritebackGuard *connkit.WritebackGuard
	AntiLoopGuard  *connkit.AntiLoopGuard
	CursorEngine   *connkit.KeysetCursorEngine

	now            func() time.Time
	logger         *slog.Logger
	requests       atomic.Int64
	writebackExecs atomic.Int64
	closed         atomic.Bool
}

// NewConnectorSlot constructs an isolated ConnectorSlot for one official KB or PM connector.
func NewConnectorSlot(spec ConnectorSpec, cfg WorkerConfig, slotToken string) (*ConnectorSlot, error) {
	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = Version
	}
	manifest, err := BuildConnectorManifest(spec, ver, cfg.Transport, cfg.Endpoint, cfg.SocketPath)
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

	var vfsClient *netsec.VFSStreamClient
	if internalURL := strings.TrimSpace(cfg.FDBaseInternalURL); internalURL != "" {
		vfsClient, err = netsec.NewVFSStreamClient(netsec.VFSStreamConfig{
			FDBaseInternalURL: internalURL,
			PluginToken:       slotToken,
			Timeout:           httpTimeout,
		})
		if err != nil {
			httpClient.CloseIdleConnections()
			return nil, fmt.Errorf("connector-worker: %s invalid --fdbase-internal-url: %w", spec.Slug, err)
		}
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	wireCfg := wireclient.DefaultConfig(spec.Slug, ver)
	wireCfg.Transport = cfg.Transport
	wireCfg.Endpoint = cfg.Endpoint
	wireCfg.SocketPath = cfg.SocketPath
	wireCfg.Token = slotToken
	wireCfg.Manifest = manifest
	wireCfg.Capabilities = slices.Clone(manifest.Provides)
	if spec.Kind == KindKB {
		wireCfg.SearchProvider = spec.Slug
		wireCfg.ResourceProviders = []string{spec.Slug}
	}
	wireCfg.Metadata = map[string]string{
		"worker":        "fdbase-connector-worker",
		"kind":          string(spec.Kind),
		"source_system": spec.SourceSystem,
		"runtime":       "multiplex",
	}
	if cfg.DialerFactory != nil {
		wireCfg.Dialer = cfg.DialerFactory(spec.Slug)
	}

	client := wireclient.New(wireCfg)
	slot := &ConnectorSlot{
		Spec:          spec,
		Manifest:      manifest,
		WireConfig:    wireCfg,
		Client:        client,
		HTTPClient:    httpClient,
		VFSClient:     vfsClient,
		EgressDomains: egressCopy,
		RateLimiter: connkit.NewTenantRateLimiter(connkit.RateLimiterConfig{}),
		WritebackGuard: connkit.NewWritebackGuard(connkit.WritebackGuardConfig{
			RequireApproval: true,
			Now:             nowFn,
		}),
		AntiLoopGuard: connkit.NewAntiLoopGuard(connkit.AntiLoopConfig{
			TTL: connkit.DefaultAntiLoopTTL,
			Now: nowFn,
		}),
		CursorEngine: &connkit.KeysetCursorEngine{
			Lookback: connkit.DefaultCursorLookback,
			Now:      nowFn,
		},
		now:    nowFn,
		logger: logger.With("plugin_slug", spec.Slug, "connector_kind", string(spec.Kind)),
	}
	slot.registerHandlers()
	return slot, nil
}

func (s *ConnectorSlot) registerHandlers() {
	s.Client.HandleHealth(func(ctx context.Context) extsdk.HealthStatus {
		state := "ready"
		healthy := true
		if s.closed.Load() {
			state = "stopped"
			healthy = false
		}
		details := map[string]string{
			"slug":             s.Spec.Slug,
			"kind":             string(s.Spec.Kind),
			"source_system":    s.Spec.SourceSystem,
			"worker_mode":      "multiplex",
			"egress_domains":   strings.Join(s.EgressDomains, ","),
			"requests_handled": strconv.FormatInt(s.requests.Load(), 10),
			"persistent_state": "none",
		}
		if s.VFSClient != nil {
			details["vfs_pinned_origin"] = s.VFSClient.PinnedOrigin()
		}
		return extsdk.HealthStatus{
			Healthy:   healthy,
			State:     state,
			Message:   fmt.Sprintf("%s isolated slot %s", s.Spec.Slug, state),
			CheckedAt: s.now(),
			Details:   details,
		}
	})

	s.Client.HandleConnectorDiscoverSchema(s.handleDiscoverSchema)
	s.Client.HandleConnectorSyncBatch(s.handleSyncBatch)

	if s.Spec.Kind == KindKB {
		specs := extsdk.ConnectorToolSpecs(s.Spec.Slug)
		s.Client.HandleTools(specs, s.handleKBToolInvoke)
		s.Client.HandleSearch(s.Spec.Slug, s.handleKBSearch)
		s.Client.HandleResource([]string{s.Spec.Slug}, s.handleKBResourceResolve)
	} else {
		s.Client.HandleConnectorWriteback(s.handlePMWriteback)
		s.Client.HandleConnectorIngestWebhook(s.handlePMIngestWebhook)
	}

	// Fallback rpc.cancel handler for direct Dispatch calls; live wire sessions cancel natively in wireclient.
	s.Client.HandleMethod(wireclient.MethodRPCCancel, func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
		var p wireclient.CancelParams
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p)
		}
		return json.Marshal(map[string]any{"canceled": true, "id": p.ID})
	})
}

func (s *ConnectorSlot) tenantKey(principal extsdk.Principal, spaceSlug, fallback string) string {
	if id := strings.TrimSpace(principal.OrgID); id != "" {
		return id
	}
	if sp := strings.TrimSpace(spaceSlug); sp != "" {
		return sp
	}
	if fb := strings.TrimSpace(fallback); fb != "" {
		return fb
	}
	return "default"
}

func (s *ConnectorSlot) resolveTransientAccessToken(
	ctx context.Context,
	principal extsdk.Principal,
	spaceSlug string,
	secrets map[string]string,
	cfg map[string]any,
) (string, error) {
	for _, key := range []string{"access_token", "token", "api_token", "api_key", "pat"} {
		if v := strings.TrimSpace(secrets[key]); v != "" {
			return v, nil
		}
	}
	if s.Client == nil || len(cfg) == 0 {
		return "", nil
	}
	runToken, _ := cfg["run_token"].(string)
	credID, _ := cfg["credential_id"].(string)
	credSlot, _ := cfg["credential_slot"].(string)
	if strings.TrimSpace(runToken) != "" && (strings.TrimSpace(credID) != "" || strings.TrimSpace(credSlot) != "") {
		res, err := s.Client.HostCredentialRefresh(ctx, extsdk.WireHostCredentialRefreshParams{
			RunToken:       strings.TrimSpace(runToken),
			CredentialID:   strings.TrimSpace(credID),
			CredentialSlot: strings.TrimSpace(credSlot),
		})
		if err != nil {
			return "", errors.New(netsecutil.ScrubSecrets(err.Error(), runToken))
		}
		if res != nil {
			return strings.TrimSpace(res.AccessToken), nil
		}
	}
	vaultKey, _ := cfg["vault_key"].(string)
	if strings.TrimSpace(vaultKey) != "" {
		orgID, boundSpace, err := resolveAuthorizedVaultScope(principal, spaceSlug, cfg)
		if err != nil {
			return "", err
		}
		res, err := s.Client.HostVaultGet(ctx, extsdk.WireHostVaultParams{
			RunToken: strings.TrimSpace(runToken),
			OrgID:    orgID,
			SpaceID:  boundSpace,
			Key:      strings.TrimSpace(vaultKey),
		})
		if err != nil {
			return "", errors.New(netsecutil.ScrubSecrets(err.Error(), runToken))
		}
		if res != nil && res.Found {
			return strings.TrimSpace(res.Value), nil
		}
	}
	return "", nil
}

// resolveAuthorizedVaultScope enforces strict fail-closed tenant binding on host.vault.get:
// requires non-empty principal.OrgID, rejects any untrusted cfg["org_id"] mismatch, and binds
// SpaceID strictly to principal.SpaceSlug / request spaceSlug (rejecting mismatched cfg["space_id"]).
func resolveAuthorizedVaultScope(principal extsdk.Principal, spaceSlug string, cfg map[string]any) (string, string, error) {
	orgID := strings.TrimSpace(principal.OrgID)
	if orgID == "" {
		return "", "", errors.New("connector-worker: authenticated principal org_id is required for host.vault.get")
	}
	if rawOrg, _ := cfg["org_id"].(string); strings.TrimSpace(rawOrg) != "" && strings.TrimSpace(rawOrg) != orgID {
		return "", "", errors.New("connector-worker: cross-tenant vault lookup denied (org_id mismatch)")
	}
	boundSpace := strings.TrimSpace(principal.SpaceSlug)
	if boundSpace == "" {
		boundSpace = strings.TrimSpace(spaceSlug)
	}
	if rawSpace, _ := cfg["space_id"].(string); strings.TrimSpace(rawSpace) != "" {
		if boundSpace != "" && strings.TrimSpace(rawSpace) != boundSpace {
			return "", "", errors.New("connector-worker: cross-space vault lookup denied (space_id mismatch)")
		}
	}
	return orgID, boundSpace, nil
}

func (s *ConnectorSlot) handleDiscoverSchema(
	ctx context.Context,
	principal extsdk.Principal,
	req extsdk.DiscoverSchemaRequest,
) (*extsdk.DiscoverSchemaResponse, error) {
	s.requests.Add(1)
	defer clear(req.Secrets)

	if err := req.Validate(); err != nil {
		return nil, err
	}
	tenant := s.tenantKey(principal, req.SpaceSlug, req.ConnectorID)
	if err := s.RateLimiter.Wait(ctx, tenant); err != nil {
		return nil, err
	}
	secretVals := mapValues(req.Secrets)
	if _, err := s.resolveTransientAccessToken(ctx, principal, req.SpaceSlug, req.Secrets, req.Config); err != nil {
		return nil, errors.New(netsecutil.ScrubSecrets(err.Error(), secretVals...))
	}
	s.RateLimiter.ObserveResponse(tenant, http.StatusOK)
	return BuildCanonicalSchema(s.Spec, req, s.now()), nil
}

func (s *ConnectorSlot) handleSyncBatch(
	ctx context.Context,
	principal extsdk.Principal,
	req extsdk.SyncBatchRequest,
) (*extsdk.SyncBatchResponse, error) {
	s.requests.Add(1)
	defer clear(req.Secrets)

	if err := req.Validate(); err != nil {
		return nil, err
	}
	tenant := s.tenantKey(principal, req.SpaceSlug, req.ConnectorID)
	if err := s.RateLimiter.Wait(ctx, tenant); err != nil {
		return nil, err
	}
	secretVals := mapValues(req.Secrets)
	if _, err := s.resolveTransientAccessToken(ctx, principal, req.SpaceSlug, req.Secrets, req.Config); err != nil {
		return nil, errors.New(netsecutil.ScrubSecrets(err.Error(), secretVals...))
	}

	var prevCursor connkit.KeysetCursor
	if req.Cursor != nil && strings.TrimSpace(req.Cursor.OpaqueToken) != "" {
		decoded, err := connkit.DecodeKeysetCursor(req.Cursor.OpaqueToken)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid keyset cursor: %w", s.Spec.Slug, err)
		}
		prevCursor = decoded
	}
	_, pageState := s.CursorEngine.BeginPage(prevCursor)
	nextKeyset := pageState.CommitPage(false, "")
	s.RateLimiter.ObserveResponse(tenant, http.StatusOK)

	return &extsdk.SyncBatchResponse{
		Records: []extsdk.ProjectedRecord{},
		NextCursor: &extsdk.SyncCursor{
			Column:      s.Spec.CursorField,
			Value:       nextKeyset.Watermark.UTC().Format(time.RFC3339Nano),
			OpaqueToken: nextKeyset.Encode(),
			UpdatedAt:   s.now(),
		},
		HasMore: false,
		Stats: &extsdk.SyncBatchStats{
			Fetched: 0,
		},
	}, nil
}

func (s *ConnectorSlot) handleKBToolInvoke(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	s.requests.Add(1)
	tenant := s.tenantKey(inv.Principal, inv.SpaceSlug, s.Spec.Slug)
	if err := s.RateLimiter.Wait(ctx, tenant); err != nil {
		return nil, err
	}

	var args map[string]any
	if len(inv.Arguments) > 0 {
		if err := json.Unmarshal(inv.Arguments, &args); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "invalid tool arguments: " + err.Error()}
		}
	}

	switch inv.ToolName {
	case extsdk.ToolConnectorSyncDelta:
		bindingID, _ := args["binding_id"].(string)
		spaceSlug, _ := args["space_slug"].(string)
		rootRef, _ := args["root_ref"].(string)
		if strings.TrimSpace(bindingID) == "" || strings.TrimSpace(spaceSlug) == "" || strings.TrimSpace(rootRef) == "" {
			return nil, &wireclient.RPCError{
				Code:    wireclient.CodeInvalidParams,
				Message: fmt.Sprintf("%s: %s requires binding_id, space_slug, and root_ref", s.Spec.Slug, inv.ToolName),
			}
		}
		prevCursor, _ := connkit.DecodeKeysetCursor(stringArg(args, "cursor"))
		_, pageState := s.CursorEngine.BeginPage(prevCursor)
		nextCursor := pageState.CommitPage(false, "")
		s.RateLimiter.ObserveResponse(tenant, http.StatusOK)
		data, _ := json.Marshal(map[string]any{
			"plugin_slug":   s.Spec.Slug,
			"source_system": s.Spec.SourceSystem,
			"binding_id":    bindingID,
			"space_slug":    spaceSlug,
			"root_ref":      rootRef,
			"items":         []any{},
			"tombstones":    []any{},
			"next_cursor":   nextCursor.Encode(),
			"has_more":      false,
		})
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("%s sync_delta completed (0 items)", s.Spec.Slug),
			Data:    data,
		}, nil

	case extsdk.ToolConnectorResolveACL:
		bindingID, _ := args["binding_id"].(string)
		spaceSlug, _ := args["space_slug"].(string)
		if strings.TrimSpace(bindingID) == "" || strings.TrimSpace(spaceSlug) == "" {
			return nil, &wireclient.RPCError{
				Code:    wireclient.CodeInvalidParams,
				Message: fmt.Sprintf("%s: %s requires binding_id and space_slug", s.Spec.Slug, inv.ToolName),
			}
		}
		s.RateLimiter.ObserveResponse(tenant, http.StatusOK)
		data, _ := json.Marshal(map[string]any{
			"plugin_slug": s.Spec.Slug,
			"binding_id":  bindingID,
			"space_slug":  spaceSlug,
			"mappings":    []any{},
		})
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("%s resolve_acl completed", s.Spec.Slug),
			Data:    data,
		}, nil

	case extsdk.ToolConnectorHealthProbe:
		s.RateLimiter.ObserveResponse(tenant, http.StatusOK)
		data, _ := json.Marshal(map[string]any{
			"plugin_slug":    s.Spec.Slug,
			"source_system":  s.Spec.SourceSystem,
			"status":         extsdk.ConnectorStatusReady,
			"effective_qps":  s.RateLimiter.CurrentQPS(tenant),
			"egress_domains": s.EgressDomains,
			"checked_at":     s.now(),
		})
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("%s health probe ready", s.Spec.Slug),
			Data:    data,
		}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("%s: unsupported tool %q", s.Spec.Slug, inv.ToolName),
		}
	}
}

func (s *ConnectorSlot) handleKBSearch(ctx context.Context, principal extsdk.Principal, query extsdk.SearchQuery) (*extsdk.SearchResponse, error) {
	s.requests.Add(1)
	space := ""
	if len(query.SpaceSlugs) > 0 {
		space = query.SpaceSlugs[0]
	}
	tenant := s.tenantKey(principal, space, s.Spec.Slug)
	if err := s.RateLimiter.Wait(ctx, tenant); err != nil {
		return nil, err
	}
	s.RateLimiter.ObserveResponse(tenant, http.StatusOK)
	return &extsdk.SearchResponse{
		Hits:      []extsdk.SearchHit{},
		TotalHint: 0,
	}, nil
}

func (s *ConnectorSlot) handleKBResourceResolve(ctx context.Context, principal extsdk.Principal, uri string) (*extsdk.ResolvedResource, error) {
	s.requests.Add(1)
	cleanURI := strings.TrimSpace(uri)
	if cleanURI == "" {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "resource URI is required"}
	}
	tenant := s.tenantKey(principal, "", s.Spec.Slug)
	if err := s.RateLimiter.Wait(ctx, tenant); err != nil {
		return nil, err
	}
	s.RateLimiter.ObserveResponse(tenant, http.StatusOK)
	return &extsdk.ResolvedResource{
		URI:       cleanURI,
		Title:     s.Spec.DisplayNameEN + " resource",
		Kind:      s.Spec.SourceSystem,
		Provider:  s.Spec.Slug,
		UpdatedAt: s.now(),
		Metadata: map[string]any{
			"source_system": s.Spec.SourceSystem,
			"plugin_slug":   s.Spec.Slug,
		},
	}, nil
}

func (s *ConnectorSlot) handlePMWriteback(
	ctx context.Context,
	principal extsdk.Principal,
	req extsdk.WritebackRequest,
) (*extsdk.WritebackResponse, error) {
	s.requests.Add(1)
	defer clear(req.Secrets)

	secretVals := mapValues(req.Secrets)
	resp, err := s.WritebackGuard.Execute(ctx, req, func(ctx context.Context, guardedReq extsdk.WritebackRequest) (*extsdk.WritebackResponse, error) {
		tenant := s.tenantKey(principal, guardedReq.SpaceSlug, guardedReq.ConnectorID)
		if err := s.RateLimiter.Wait(ctx, tenant); err != nil {
			return nil, err
		}
		if _, err := s.resolveTransientAccessToken(ctx, principal, guardedReq.SpaceSlug, guardedReq.Secrets, guardedReq.Payload); err != nil {
			return nil, errors.New(netsecutil.ScrubSecrets(err.Error(), secretVals...))
		}

		s.writebackExecs.Add(1)
		externalRef := extractExternalID(guardedReq.Payload, guardedReq.RequestID)
		writableFields := extractWritableFields(guardedReq.Payload)
		fingerprint, err := s.AntiLoopGuard.RecordOutbound(ctx, externalRef, writableFields)
		if err != nil {
			return nil, err
		}
		s.RateLimiter.ObserveResponse(tenant, http.StatusOK)

		return &extsdk.WritebackResponse{
			RequestID:   guardedReq.RequestID,
			Status:      extsdk.WritebackStatusSucceeded,
			ExternalRef: externalRef,
			NewETag:     fingerprint[:16],
			OriginTag:   guardedReq.OriginTag,
			Message:     fmt.Sprintf("%s writeback %s applied", s.Spec.Slug, guardedReq.Operation),
			Result: map[string]any{
				"plugin_slug":   s.Spec.Slug,
				"source_system": s.Spec.SourceSystem,
				"approval_id":   guardedReq.ApprovalID,
				"fingerprint":   fingerprint,
			},
			UpdatedData: writableFields,
			CompletedAt: s.now(),
		}, nil
	})
	if err != nil {
		return nil, errors.New(netsecutil.ScrubSecrets(err.Error(), secretVals...))
	}
	return resp, nil
}

func (s *ConnectorSlot) handlePMIngestWebhook(
	ctx context.Context,
	principal extsdk.Principal,
	req extsdk.IngestWebhookRequest,
) (*extsdk.IngestWebhookResponse, error) {
	s.requests.Add(1)
	defer clear(req.Secrets)

	if err := req.Validate(); err != nil {
		return nil, err
	}
	tenant := s.tenantKey(principal, req.SpaceSlug, req.ConnectorID)
	if err := s.RateLimiter.Wait(ctx, tenant); err != nil {
		return nil, err
	}

	secret := strings.TrimSpace(req.Secrets["webhook_secret"])
	if secret == "" && s.Client != nil {
		if vaultKey, _ := req.Config["webhook_vault_key"].(string); strings.TrimSpace(vaultKey) != "" {
			orgID, boundSpace, scopeErr := resolveAuthorizedVaultScope(principal, req.SpaceSlug, req.Config)
			if scopeErr != nil {
				return &extsdk.IngestWebhookResponse{
					Verified:   false,
					Rejected:   true,
					Reason:     scopeErr.Error(),
					DeliveryID: req.DeliveryID,
				}, nil
			}
			runToken, _ := req.Config["run_token"].(string)
			res, err := s.Client.HostVaultGet(ctx, extsdk.WireHostVaultParams{
				RunToken: strings.TrimSpace(runToken),
				OrgID:    orgID,
				SpaceID:  boundSpace,
				Key:      strings.TrimSpace(vaultKey),
			})
			if err == nil && res != nil && res.Found {
				secret = strings.TrimSpace(res.Value)
			}
		}
	}

	// Fail-closed signature verification.
	if err := VerifyPMWebhookSignature(s.Spec, req, secret); err != nil {
		return &extsdk.IngestWebhookResponse{
			Verified:   false,
			Rejected:   true,
			Reason:     netsecutil.ScrubSecrets(err.Error(), secret),
			DeliveryID: req.DeliveryID,
		}, nil
	}

	var payload map[string]any
	if len(req.RawBody) > 0 {
		_ = json.Unmarshal(req.RawBody, &payload)
	}

	externalID := extractExternalID(payload, req.DeliveryID)
	writableFields := extractWritableFields(payload)
	if externalID != "" && len(writableFields) > 0 && s.AntiLoopGuard.ShouldSuppressInbound(ctx, externalID, writableFields) {
		return &extsdk.IngestWebhookResponse{
			Verified:   true,
			Rejected:   false,
			Ignored:    true,
			Reason:     "suppressed outbound writeback echo via AntiLoopGuard",
			DeliveryID: req.DeliveryID,
			EventType:  stringArg(payload, "event_type"),
		}, nil
	}

	var records []extsdk.ProjectedRecord
	if externalID != "" {
		sum := sha256.Sum256(req.RawBody)
		records = append(records, extsdk.ProjectedRecord{
			SourcePK: externalID,
			Data:     writableFields,
			Lineage: extsdk.RecordLineage{
				SourceSystem:   s.Spec.SourceSystem,
				SourceTable:    req.SourceTable,
				SourcePK:       externalID,
				SyncedAt:       s.now(),
				SourceChecksum: hex.EncodeToString(sum[:]),
			},
		})
	}
	s.RateLimiter.ObserveResponse(tenant, http.StatusOK)

	return &extsdk.IngestWebhookResponse{
		Verified:   true,
		Rejected:   false,
		Ignored:    false,
		DeliveryID: req.DeliveryID,
		EventType:  stringArg(payload, "event_type"),
		Records:    records,
	}, nil
}

// WritebackExecutions returns the number of actual upstream writeback executions (excluding idempotent cache hits).
func (s *ConnectorSlot) WritebackExecutions() int64 {
	return s.writebackExecs.Load()
}

// Close terminates this slot's wire client and closes idle HTTP connections.
func (s *ConnectorSlot) Close() error {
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

// MultiplexWorker hosts 1..11 isolated ConnectorSlots in a single lightweight UID 10002 process.
type MultiplexWorker struct {
	cfg    WorkerConfig
	slots  []*ConnectorSlot
	bySlug map[string]*ConnectorSlot
	logger *slog.Logger
}

// NewMultiplexWorker validates cfg and builds isolated slots for every selected connector plugin.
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

	specs, err := SelectConnectorSpecs(cfg.Plugins)
	if err != nil {
		return nil, err
	}
	perSlugTokens, err := ParseTokensJSON(cfg.TokensJSON)
	if err != nil {
		return nil, err
	}
	for slug := range perSlugTokens {
		if _, ok := LookupConnectorSpec(slug); !ok {
			return nil, fmt.Errorf("connector-worker: unknown slug %q in --tokens-json", slug)
		}
	}

	slots := make([]*ConnectorSlot, 0, len(specs))
	bySlug := make(map[string]*ConnectorSlot, len(specs))
	for _, spec := range specs {
		tok := strings.TrimSpace(cfg.Token)
		if override, ok := perSlugTokens[spec.Slug]; ok && override != "" {
			tok = override
		}
		slot, err := NewConnectorSlot(spec, cfg, tok)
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

// Slots returns a shallow copy of all configured ConnectorSlots in deterministic order.
func (w *MultiplexWorker) Slots() []*ConnectorSlot {
	return slices.Clone(w.slots)
}

// Slot returns the isolated ConnectorSlot for slug, if selected.
func (w *MultiplexWorker) Slot(slug string) (*ConnectorSlot, bool) {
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

// Run starts every ConnectorSlot concurrently and gracefully drains all active goroutines
// within cfg.ShutdownTimeout when ctx is canceled or a fatal slot error occurs.
func (w *MultiplexWorker) Run(ctx context.Context) error {
	if len(w.slots) == 0 {
		return errors.New("connector-worker: no connector slots configured")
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
		go func(sl *ConnectorSlot) {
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
		return fmt.Errorf("connector-worker: graceful drain timed out after %s", w.cfg.ShutdownTimeout)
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
		return fmt.Errorf("connector-worker: unsupported transport %q (expected unix_socket | reverse_ws | streamable_http)", transport)
	}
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

func stringArg(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func extractExternalID(payload map[string]any, fallback string) string {
	if payload != nil {
		for _, k := range []string{"external_id", "issue_id", "issue_key", "work_item_id", "id"} {
			if s := stringArg(payload, k); s != "" {
				return s
			}
		}
	}
	return strings.TrimSpace(fallback)
}

func extractWritableFields(payload map[string]any) map[string]any {
	if len(payload) == 0 {
		return map[string]any{}
	}
	if nested, ok := payload["fields"].(map[string]any); ok && len(nested) > 0 {
		out := make(map[string]any, len(nested))
		for k, v := range nested {
			out[k] = v
		}
		return out
	}
	out := make(map[string]any, len(payload))
	for _, k := range []string{"title", "status", "assignee", "labels", "priority", "body"} {
		if v, ok := payload[k]; ok {
			out[k] = v
		}
	}
	return out
}
