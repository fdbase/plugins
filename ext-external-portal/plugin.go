package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const maxGuestBodyBytes = 1 << 20 // 1 MiB

// Config configures the ext-external-portal sidecar plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "unix_socket" | "reverse_ws" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	DatabaseURL       string
	HeartbeatInterval time.Duration
	SigningSecret     string
	PublicBaseURL     string
	DefaultTTLHours   int
	DataDir           string
	ExtraStripFields  []string
	Now               func() time.Time
	Store             PortalStorage
	Dialer            func(ctx context.Context) (wireclient.Transport, error)
}

// Plugin serves the External Partner Portal tools, internal Tone UI workbench,
// and guest reconciliation HTTP endpoints over FDBase ext/wire v2.
type Plugin struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	signer     *PortalTokenSigner
	store      PortalStorage
	now        func() time.Time
	settingsMu sync.RWMutex
	closeOnce  sync.Once
}

// NewPlugin validates the embedded manifest and configuration, initializes the signer and
// dual-mode store (PG17 app_external_portal when DatabaseURL is set, else memory/file fallback),
// and wires all 6 portal tools, embedded static assets, internal workbench REST APIs,
// and guest reconciliation routes onto the ext/wire v2 client.
func NewPlugin(cfg Config) (*Plugin, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded external-portal manifest: %w", err)
	}
	if len(m.Permissions.EgressDomains) != 0 {
		return nil, errors.New("ext-external-portal must declare empty egressDomains (offline plugin)")
	}

	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportUnixSocket)
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if strings.TrimSpace(cfg.PublicBaseURL) == "" {
		cfg.PublicBaseURL = defaultPublicBaseURL
	}
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	if cfg.DefaultTTLHours <= 0 {
		cfg.DefaultTTLHours = defaultTTLHours
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	signer, err := NewPortalTokenSigner(cfg.SigningSecret, cfg.Now)
	if err != nil {
		return nil, err
	}

	storeCfg := PortalStoreConfig{
		Signer:           signer,
		DataDir:          cfg.DataDir,
		ExtraStripFields: cfg.ExtraStripFields,
		DefaultTTLHours:  cfg.DefaultTTLHours,
		Now:              cfg.Now,
	}

	store := cfg.Store
	if store == nil {
		if strings.TrimSpace(cfg.DatabaseURL) != "" {
			initCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			pgStore, err := NewPGStore(initCtx, cfg.DatabaseURL, storeCfg)
			if err != nil {
				return nil, fmt.Errorf("init app_external_portal pg17 store: %s", scrubSecrets(err.Error(), cfg.DatabaseURL, cfg.Token, cfg.SigningSecret))
			}
			store = pgStore
		} else {
			memStore, err := NewPortalStore(storeCfg)
			if err != nil {
				return nil, err
			}
			store = memStore
		}
	}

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
		signer:   signer,
		store:    store,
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
			"cap.external.portal/v1",
			"http.assets",
			wireclient.MethodHTTPInvoke,
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    p.wrapDialer(cfg),
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		active := p.store.ActiveCount()
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("ext-external-portal ready (%d active portal link(s))", active),
			CheckedAt: p.now().UTC(),
			Details: map[string]string{
				"slug":           p.cfg.Slug,
				"version":        p.cfg.Version,
				"schema":         AppExternalPortalSchemaName,
				"storage_mode":   p.store.StorageMode(),
				"active_portals": strconv.Itoa(active),
			},
		}
	}).HandleTools(PortalToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP)

	return p, nil
}

// PortalToolSpecs returns the 6 standardized AI Agent ToolSpecs registered by ext-external-portal.
func PortalToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	if strings.TrimSpace(pluginSlug) == "" {
		pluginSlug = defaultPortalSlug
	}
	return []extsdk.ToolSpec{
		{
			Name:           ToolPortalCreateLink,
			Title:          "Create Partner Reconciliation Link",
			Description:    "Physically strip confidential fields (cost_price, unit_cost, margin, profit, internal_notes, bottom_price + custom blacklist) and issue a time-limited, HMAC-SHA256 signed login-free reconciliation link.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"doc_no", "partner_name"},
				"properties": map[string]any{
					"doc_id":             map[string]any{"type": "string", "description": "Optional upstream document ID."},
					"doc_no":             map[string]any{"type": "string", "description": "Business document number (e.g. ST-2026-12-001)."},
					"doc_type":           map[string]any{"type": "string", "enum": []string{DocTypeQuotation, DocTypePurchaseOrder, DocTypeDeliveryNote, DocTypeMonthlyStatement}, "default": DocTypeMonthlyStatement},
					"title":              map[string]any{"type": "string", "description": "Display title shown on the partner reconciliation page."},
					"partner_name":       map[string]any{"type": "string", "description": "External customer or supplier company name."},
					"partner_role":       map[string]any{"type": "string", "enum": []string{PartnerRoleCustomer, PartnerRoleSupplier}, "default": PartnerRoleCustomer},
					"issuer_name":        map[string]any{"type": "string", "description": "Issuing company name displayed on the portal header."},
					"currency":           map[string]any{"type": "string", "description": "Currency code (e.g. CNY, USD, EUR)."},
					"total_amount":       map[string]any{"type": "string", "description": "Formatted total amount."},
					"document":           map[string]any{"type": "object", "description": "Document metadata map (confidential fields are stripped recursively)."},
					"line_items":         map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "Line item rows (confidential fields are stripped recursively)."},
					"extra_strip_fields": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Additional confidential field names to strip for this link."},
					"ttl_hours":          map[string]any{"type": "integer", "minimum": 1, "maximum": maxTTLHours, "default": defaultTTLHours},
					"ttl_seconds":        map[string]any{"type": "integer", "minimum": 1, "description": "Optional fine-grained TTL in seconds (overrides ttl_hours when set)."},
					"created_by":         map[string]any{"type": "string", "description": "Optional internal creator name."},
				},
			},
		},
		{
			Name:           ToolPortalRevokeLink,
			Title:          "Revoke Partner Reconciliation Link",
			Description:    "Immediately revoke an external reconciliation link so further guest access is rejected while preserving audit and signoff records.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"portal_id"},
				"properties": map[string]any{
					"portal_id":  map[string]any{"type": "string", "description": "Target portal_id to revoke."},
					"revoked_by": map[string]any{"type": "string", "description": "Optional operator name."},
					"reason":     map[string]any{"type": "string", "description": "Optional revocation reason."},
				},
			},
		},
		{
			Name:           ToolPortalGetStatus,
			Title:          "Get Reconciliation Portal Status",
			Description:    "Retrieve full internal status of a reconciliation portal including access counts, line-item disputes, external comments, internal-only whispers, stripped field audit paths, and signoff certificate.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"portal_id"},
				"properties": map[string]any{
					"portal_id": map[string]any{"type": "string", "description": "Target portal_id to inspect."},
				},
			},
		},
		{
			Name:           ToolPortalAddInternalWhisper,
			Title:          "Add Internal-Only Note",
			Description:    "Append an internal-only collaboration note to a reconciliation portal. Internal whispers are physically isolated and never exposed to external partners.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"space:write"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"portal_id", "message"},
				"properties": map[string]any{
					"portal_id": map[string]any{"type": "string", "description": "Target portal_id."},
					"author":    map[string]any{"type": "string", "description": "Internal author name."},
					"message":   map[string]any{"type": "string", "description": "Internal-only whisper note content."},
				},
			},
		},
		{
			Name:           ToolPortalListDisputes,
			Title:          "List Line-Item Disputes",
			Description:    "List line-item disputes submitted by customers or suppliers for a specific portal_id or across all portals, with optional status filtering.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"portal_id": map[string]any{"type": "string", "description": "Optional portal_id; omit to list disputes across all portals."},
					"status":    map[string]any{"type": "string", "enum": []string{"all", "open", "resolved"}, "default": "all"},
				},
			},
		},
		{
			Name:           ToolPortalExportProof,
			Title:          "Export E-Signoff Proof Bundle",
			Description:    "Export a verifiable, tamper-evident reconciliation & e-signoff proof bundle with canonical document SHA-256 snapshot, signer identity, UTC timestamp, source IP, and HMAC proof signature.",
			PluginSlug:     pluginSlug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"space:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"portal_id"},
				"properties": map[string]any{
					"portal_id":      map[string]any{"type": "string", "description": "Target portal_id to export."},
					"allow_unsigned": map[string]any{"type": "boolean", "default": false, "description": "Allow exporting a draft bundle even before e-signoff."},
				},
			},
		},
	}
}

// Run starts the ext/wire v2 sidecar session until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()
	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases resources held by the wire client and backing PG17 / memory store.
func (p *Plugin) Close() {
	p.closeOnce.Do(func() {
		if p.client != nil {
			_ = p.client.Close()
		}
		if p.store != nil {
			p.store.Close()
		}
	})
}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// StorageMode returns the active storage backend ("pg17" or "memory").
func (p *Plugin) StorageMode() string { return p.store.StorageMode() }

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func (p *Plugin) scrub(msg string) string {
	return scrubSecrets(msg, p.cfg.SigningSecret, p.cfg.Token, p.cfg.DatabaseURL)
}

func resolvePortalToolPrincipal(ctx context.Context, inv extsdk.ToolInvocation) extsdk.Principal {
	principal := inv.Principal
	if strings.TrimSpace(principal.UserID) == "" && !principal.IsPublicChannelPrincipal() {
		if ctxP, ok := extsdk.PrincipalFromContext(ctx); ok {
			principal = ctxP
		}
	}
	if strings.TrimSpace(principal.SpaceSlug) == "" && strings.TrimSpace(inv.SpaceSlug) != "" {
		principal.SpaceSlug = strings.TrimSpace(inv.SpaceSlug)
	}
	if strings.EqualFold(strings.TrimSpace(inv.ConversationVisibility), "public") && !principal.IsPublicChannelPrincipal() {
		principal = extsdk.DerivePublicChannelPrincipal(principal, principal.SpaceSlug, nil)
	}
	return principal
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	principal := resolvePortalToolPrincipal(ctx, inv)

	var write bool
	switch inv.ToolName {
	case ToolPortalCreateLink, ToolPortalRevokeLink, ToolPortalAddInternalWhisper:
		write = true
	case ToolPortalGetStatus, ToolPortalListDisputes, ToolPortalExportProof:
		write = false
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown portal tool %q", inv.ToolName),
		}
	}

	if err := requireInternalPrincipal(principal, write); err != nil {
		return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
	}
	tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, principal)
	if err != nil {
		return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
	}

	switch inv.ToolName {
	case ToolPortalCreateLink:
		return p.handleCreateLink(tenantCtx, scope, principal, inv.Arguments)
	case ToolPortalRevokeLink:
		return p.handleRevokeLink(tenantCtx, scope, principal, inv.Arguments)
	case ToolPortalGetStatus:
		return p.handleGetStatus(tenantCtx, scope, inv.Arguments)
	case ToolPortalAddInternalWhisper:
		return p.handleAddInternalWhisper(tenantCtx, scope, principal, inv.Arguments)
	case ToolPortalListDisputes:
		return p.handleListDisputes(tenantCtx, scope, inv.Arguments)
	case ToolPortalExportProof:
		return p.handleExportProof(tenantCtx, scope, inv.Arguments)
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown portal tool %q", inv.ToolName),
		}
	}
}

func (p *Plugin) currentPublicBaseURL() string {
	p.settingsMu.RLock()
	defer p.settingsMu.RUnlock()
	return p.cfg.PublicBaseURL
}

func (p *Plugin) createLinkPayload(rec *PortalRecord, tokenStr string) map[string]any {
	baseURL := p.currentPublicBaseURL()
	escapedToken := url.QueryEscape(tokenStr)
	portalURL := fmt.Sprintf("%s/portal?token=%s", baseURL, escapedToken)
	publicPath := fmt.Sprintf("%s/portal?token=%s", publicPortalPrefix, escapedToken)
	apiURL := fmt.Sprintf("%s/api/portal", baseURL)
	return map[string]any{
		"portal_id":          rec.PortalID,
		"org_id":             rec.OrgID,
		"space_id":           rec.SpaceID,
		"doc_id":             rec.DocID,
		"doc_no":             rec.DocNo,
		"doc_type":           rec.DocType,
		"title":              rec.Title,
		"partner_name":       rec.PartnerName,
		"partner_role":       rec.PartnerRole,
		"status":             rec.Status,
		"token":              tokenStr,
		"portal_url":         portalURL,
		"public_path":        publicPath,
		"api_url":            apiURL,
		"expires_at":         rec.ExpiresAt,
		"content_hash":       rec.ContentHash,
		"stripped_fields":    rec.StrippedFields,
		"sanitized_document": rec.SanitizedDocument,
		"sanitized_lines":    rec.SanitizedLines,
	}
}

func (p *Plugin) handleCreateLink(ctx context.Context, scope appstorekit.TenantScope, principal extsdk.Principal, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in CreatePortalParams
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
	}
	if strings.TrimSpace(in.CreatedBy) == "" {
		in.CreatedBy = principal.UserID
	}
	rec, tokenStr, err := p.store.CreatePortal(ctx, scope, in)
	if err != nil {
		return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
	}

	payload := p.createLinkPayload(rec, tokenStr)
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Created login-free portal link %s for %s (%s), stripped %d confidential field(s), expires %s.",
		rec.PortalID, rec.DocNo, rec.PartnerName, len(rec.StrippedFields), rec.ExpiresAt.Format(time.RFC3339))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleRevokeLink(ctx context.Context, scope appstorekit.TenantScope, principal extsdk.Principal, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID  string `json:"portal_id"`
		RevokedBy string `json:"revoked_by,omitempty"`
		Reason    string `json:"reason,omitempty"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
	}
	revokedBy := strings.TrimSpace(in.RevokedBy)
	if revokedBy == "" {
		revokedBy = principal.UserID
	}
	rec, err := p.store.RevokePortal(ctx, scope, in.PortalID, revokedBy, in.Reason)
	if err != nil {
		return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
	}
	data, _ := json.Marshal(map[string]any{
		"portal_id":     rec.PortalID,
		"doc_no":        rec.DocNo,
		"status":        rec.Status,
		"revoked_at":    rec.RevokedAt,
		"revoked_by":    rec.RevokedBy,
		"revoke_reason": rec.RevokeReason,
	})
	return &extsdk.ToolResult{
		Content: fmt.Sprintf("Revoked portal link %s (%s).", rec.PortalID, rec.DocNo),
		Data:    data,
	}, nil
}

func (p *Plugin) handleGetStatus(ctx context.Context, scope appstorekit.TenantScope, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID string `json:"portal_id"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
	}
	rec, err := p.store.GetInternalStatus(ctx, scope, in.PortalID)
	if err != nil {
		return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
	}
	data, _ := json.Marshal(rec)
	summary := fmt.Sprintf("Portal %s (%s): status=%s, views=%d, disputes=%d, external_comments=%d, internal_whispers=%d.",
		rec.PortalID, rec.DocNo, rec.Status, rec.AccessCount, len(rec.Disputes), len(rec.ExternalComments), len(rec.InternalWhispers))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleAddInternalWhisper(ctx context.Context, scope appstorekit.TenantScope, principal extsdk.Principal, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID string `json:"portal_id"`
		Author   string `json:"author,omitempty"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
	}
	author := strings.TrimSpace(in.Author)
	if author == "" {
		author = principal.UserID
	}
	w, err := p.store.AddInternalWhisper(ctx, scope, in.PortalID, author, in.Message)
	if err != nil {
		return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
	}
	data, _ := json.Marshal(map[string]any{
		"portal_id": in.PortalID,
		"whisper":   w,
	})
	return &extsdk.ToolResult{
		Content: fmt.Sprintf("Added internal-only whisper %s to portal %s.", w.ID, in.PortalID),
		Data:    data,
	}, nil
}

func (p *Plugin) handleListDisputes(ctx context.Context, scope appstorekit.TenantScope, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID string `json:"portal_id,omitempty"`
		Status   string `json:"status,omitempty"`
	}
	if len(bytes.TrimSpace(rawArgs)) > 0 {
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
		}
	}
	items, err := p.store.ListDisputes(ctx, scope, in.PortalID, in.Status)
	if err != nil {
		return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
	}
	data, _ := json.Marshal(map[string]any{
		"count":    len(items),
		"disputes": items,
	})
	return &extsdk.ToolResult{
		Content: fmt.Sprintf("Found %d dispute(s).", len(items)),
		Data:    data,
	}, nil
}

func (p *Plugin) handleExportProof(ctx context.Context, scope appstorekit.TenantScope, rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID      string `json:"portal_id"`
		AllowUnsigned bool   `json:"allow_unsigned,omitempty"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: p.scrub(err.Error())}
	}
	bundle, err := p.store.ExportProof(ctx, scope, in.PortalID, in.AllowUnsigned)
	if err != nil {
		return &extsdk.ToolResult{Content: p.scrub(err.Error()), IsError: true}, nil
	}
	data, _ := json.Marshal(bundle)
	return &extsdk.ToolResult{
		Content: fmt.Sprintf("Exported proof bundle for %s (%s): verified=%v.", bundle.PortalID, bundle.DocNo, bundle.Verified),
		Data:    data,
	}, nil
}

func requireInternalPrincipal(principal extsdk.Principal, write bool) error {
	if principal.IsPublicChannelPrincipal() {
		return appstorekit.ErrPublicChannelWriteDenied
	}
	role := strings.ToLower(strings.TrimSpace(principal.Role))
	if role == "channel_public" || role == "guest" {
		return appstorekit.ErrForbidden
	}
	if write {
		return appstorekit.RequireWriteAccess(principal, "space:write")
	}
	return appstorekit.RequireReadAccess(principal)
}

func (p *Plugin) internalJSONError(err error) wireclient.HTTPInvokeResult {
	var status int
	var code string
	var msg string
	switch {
	case errors.Is(err, ErrUnauthorized), errors.Is(err, appstorekit.ErrUnauthenticated):
		status, code, msg = http.StatusUnauthorized, "UNAUTHORIZED", "登录状态已失效，请刷新工作台后重试"
	case errors.Is(err, ErrForbidden), errors.Is(err, appstorekit.ErrForbidden), errors.Is(err, appstorekit.ErrPublicChannelWriteDenied):
		status, code, msg = http.StatusForbidden, "FORBIDDEN", "当前账号没有执行该内部管理操作的权限"
	case errors.Is(err, appstorekit.ErrMissingTenantScope):
		status, code, msg = http.StatusForbidden, "MISSING_TENANT_SCOPE", "缺少有效的组织或空间隔离上下文"
	case errors.Is(err, ErrPortalNotFound), errors.Is(err, ErrDisputeNotFound):
		status, code, msg = http.StatusNotFound, "NOT_FOUND", "未找到目标对账单据或争议记录"
	case errors.Is(err, ErrPortalUnsigned):
		status, code, msg = http.StatusConflict, "PORTAL_UNSIGNED", "该单据尚未完成对方电子签认"
	case errors.Is(err, ErrPortalLocked):
		status, code, msg = http.StatusConflict, "PORTAL_LOCKED", "该单据已签认锁定"
	case errors.Is(err, ErrInvalidInput):
		status, code, msg = http.StatusBadRequest, "INVALID_INPUT", p.scrub(err.Error())
	default:
		status, code, msg = http.StatusInternalServerError, "INTERNAL_ERROR", "服务处理失败，请稍后重试"
	}
	return wireclient.JSONResponse(status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	})
}

// handleWireHTTP serves:
// 1. Embedded Tone UI v1.3 internal workbench static assets (`/apps/ext-external-portal/*`),
// 2. Guest login-free reconciliation HTML & APIs (`/portal`, `/api/portal`, `/api/disputes`, `/api/comments`, `/api/signoff`),
// 3. Authenticated internal workbench REST APIs (`/portals`, `/portals/{id}`, `/disputes`, etc.).
func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}
	rawPathNoQuery := rawPath
	if idx := strings.IndexByte(rawPathNoQuery, '?'); idx >= 0 {
		rawPathNoQuery = rawPathNoQuery[:idx]
	}

	// 1. Static read-only frontend assets served at /apps/ext-external-portal/*
	if rawPathNoQuery == "/apps/ext-external-portal" || strings.HasPrefix(rawPathNoQuery, "/apps/ext-external-portal/") {
		if method != http.MethodGet && method != http.MethodHead {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		data, ct, ok := ReadEmbeddedWebAsset(rawPathNoQuery)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "asset not found"}), nil
		}
		cc := "public, max-age=300"
		if strings.HasPrefix(ct, "text/html") {
			cc = "no-cache"
		}
		if method == http.MethodHead {
			return transparentTextResponse(http.StatusOK, ct, "", map[string]string{"Cache-Control": cc}), nil
		}
		if strings.HasPrefix(ct, "text/") || ct == "image/svg+xml" || ct == "application/json" {
			return transparentTextResponse(http.StatusOK, ct, string(data), map[string]string{"Cache-Control": cc}), nil
		}
		return transparentBytesResponse(http.StatusOK, ct, data, map[string]string{"Cache-Control": cc}), nil
	}

	// 2. Strip host route prefixes (accept /public/ext/ext-external-portal/*, /api/v1/ext/routes/ext-external-portal/*,
	// /api/v1/ext/ext-external-portal/*, and host-stripped relative paths).
	cleanPath, isPublicPrefix := stripPortalRoutePrefix(rawPathNoQuery)
	if isPublicPrefix && !isPublicGuestRoute(cleanPath) {
		return wireclient.JSONResponse(http.StatusForbidden, map[string]any{
			"error": map[string]string{
				"code":    "PUBLIC_ROUTE_FORBIDDEN",
				"message": "该路径不支持外部免登录公开访问",
			},
		}), nil
	}

	segs := splitPathSegments(cleanPath)
	q, _ := url.ParseQuery(req.Query)

	token := extractGuestToken(req.Headers, req.Query)
	sourceIP := extractClientIP(req.Headers, "")
	userAgent := getHeaderFold(req.Headers, "User-Agent")

	switch {
	// --- Operational Health ---
	case cleanPath == "/healthz" && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":        true,
			"state":          "ready",
			"plugin":         p.cfg.Slug,
			"version":        p.cfg.Version,
			"schema":         AppExternalPortalSchemaName,
			"storage_mode":   p.store.StorageMode(),
			"active_portals": p.store.ActiveCount(),
		}), nil

	// --- Mobile Tone IR Summary (`tone.blocks/v1` default, `?schema=v2` for `tone.blocks/v2`) ---
	case cleanPath == "/mobile/summary":
		if method != http.MethodGet {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		return p.handleMobileSummary(ctx, req.Principal, req.Query), nil

	// --- Runtime Settings (Read: Authenticated Member/Viewer, Update: Admin/Owner Only) ---
	case cleanPath == "/settings":
		if method == http.MethodGet {
			if err := requireInternalPrincipal(req.Principal, false); err != nil {
				return p.internalJSONError(err), nil
			}
			if _, err := appstorekit.RequireTenant(req.Principal); err != nil {
				return p.internalJSONError(err), nil
			}
			p.settingsMu.RLock()
			resp := map[string]any{
				"public_base_url":    p.cfg.PublicBaseURL,
				"public_base_path":   publicPortalPrefix,
				"default_ttl_hours":  p.cfg.DefaultTTLHours,
				"extra_strip_fields": append([]string(nil), p.cfg.ExtraStripFields...),
			}
			p.settingsMu.RUnlock()
			return wireclient.JSONResponse(http.StatusOK, resp), nil
		}
		if method == http.MethodPut || method == http.MethodPatch {
			if err := appstorekit.RequireAdminAccess(req.Principal, "space:admin"); err != nil {
				return p.internalJSONError(err), nil
			}
			if _, err := appstorekit.RequireTenant(req.Principal); err != nil {
				return p.internalJSONError(err), nil
			}
			var in struct {
				PublicBaseURL    *string  `json:"public_base_url,omitempty"`
				DefaultTTLHours  *int     `json:"default_ttl_hours,omitempty"`
				ExtraStripFields []string `json:"extra_strip_fields,omitempty"`
			}
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return p.internalJSONError(fmt.Errorf("%w: invalid settings payload", ErrInvalidInput)), nil
			}
			p.settingsMu.Lock()
			if in.PublicBaseURL != nil {
				trimmed := strings.TrimRight(strings.TrimSpace(*in.PublicBaseURL), "/")
				if trimmed == "" {
					p.settingsMu.Unlock()
					return p.internalJSONError(fmt.Errorf("%w: public_base_url cannot be empty", ErrInvalidInput)), nil
				}
				p.cfg.PublicBaseURL = trimmed
			}
			if in.DefaultTTLHours != nil {
				if *in.DefaultTTLHours < 1 || *in.DefaultTTLHours > maxTTLHours {
					p.settingsMu.Unlock()
					return p.internalJSONError(fmt.Errorf("%w: default_ttl_hours must be between 1 and %d", ErrInvalidInput, maxTTLHours)), nil
				}
				p.cfg.DefaultTTLHours = *in.DefaultTTLHours
			}
			if in.ExtraStripFields != nil {
				p.cfg.ExtraStripFields = append([]string(nil), in.ExtraStripFields...)
			}
			resp := map[string]any{
				"public_base_url":    p.cfg.PublicBaseURL,
				"public_base_path":   publicPortalPrefix,
				"default_ttl_hours":  p.cfg.DefaultTTLHours,
				"extra_strip_fields": append([]string(nil), p.cfg.ExtraStripFields...),
			}
			p.settingsMu.Unlock()
			return wireclient.JSONResponse(http.StatusOK, resp), nil
		}

	// --- Public Guest Routes (HMAC Tenant-Bound Token Authenticated, Zero Host Session) ---
	case (cleanPath == "/portal" || cleanPath == "/p" || cleanPath == "/view") && method == http.MethodGet:
		view, err := p.store.GetExternalView(ctx, token, sourceIP)
		if err != nil {
			code, title, msg := mapGuestError(err)
			return htmlWireResponse(code, RenderPortalErrorHTML(code, title, msg)), nil
		}
		htmlBody, err := RenderPortalHTML(*view)
		if err != nil {
			return htmlWireResponse(http.StatusInternalServerError, RenderPortalErrorHTML(500, "页面渲染失败", "请稍后重试或联系发起方。")), nil
		}
		return htmlWireResponse(http.StatusOK, htmlBody), nil

	case (cleanPath == "/api/portal" || cleanPath == "/api/document") && method == http.MethodGet:
		view, err := p.store.GetExternalView(ctx, token, sourceIP)
		if err != nil {
			return guestJSONError(err, p.cfg.SigningSecret, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusOK, view), nil

	case cleanPath == "/api/disputes" && method == http.MethodPost:
		var in ExternalDisputeInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid dispute JSON payload"}), nil
		}
		dispute, status, err := p.store.SubmitDispute(ctx, token, in, sourceIP)
		if err != nil {
			return guestJSONError(err, p.cfg.SigningSecret, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusCreated, map[string]any{
			"dispute": dispute,
			"status":  status,
		}), nil

	case cleanPath == "/api/comments" && method == http.MethodPost:
		var in ExternalCommentInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid comment JSON payload"}), nil
		}
		comment, err := p.store.AddExternalComment(ctx, token, in, sourceIP)
		if err != nil {
			return guestJSONError(err, p.cfg.SigningSecret, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusCreated, map[string]any{
			"comment": comment,
		}), nil

	case cleanPath == "/api/signoff" && method == http.MethodPost:
		var in ExternalSignoffInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid signoff JSON payload"}), nil
		}
		signoff, err := p.store.SignoffPortal(ctx, token, in, sourceIP, userAgent)
		if err != nil {
			return guestJSONError(err, p.cfg.SigningSecret, p.cfg.Token, p.cfg.DatabaseURL), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"status":  StatusSigned,
			"locked":  true,
			"signoff": signoff,
		}), nil

	// --- Internal Workbench REST Routes (Require Authenticated Internal Principal + Tenant Scope) ---
	case len(segs) == 1 && segs[0] == "portals":
		if method == http.MethodGet {
			if err := requireInternalPrincipal(req.Principal, false); err != nil {
				return p.internalJSONError(err), nil
			}
			tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return p.internalJSONError(err), nil
			}
			allPortals, err := p.store.ListPortals(tenantCtx, scope, "", "", "")
			if err != nil {
				return p.internalJSONError(err), nil
			}
			summary := computePortalSummary(allPortals)
			statusF := q.Get("status")
			roleF := q.Get("role")
			queryF := q.Get("q")
			var filtered []PortalRecord
			if statusF == "" && roleF == "" && queryF == "" {
				filtered = allPortals
			} else {
				filtered = make([]PortalRecord, 0, len(allPortals))
				for _, rec := range allPortals {
					if matchesPortalFilter(rec, statusF, roleF, queryF) {
						filtered = append(filtered, rec)
					}
				}
			}
			return wireclient.JSONResponse(http.StatusOK, map[string]any{
				"portals": filtered,
				"summary": summary,
			}), nil
		}
		if method == http.MethodPost {
			if err := requireInternalPrincipal(req.Principal, true); err != nil {
				return p.internalJSONError(err), nil
			}
			tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
			if err != nil {
				return p.internalJSONError(err), nil
			}
			var in CreatePortalParams
			dec := json.NewDecoder(bytes.NewReader(req.Body))
			dec.UseNumber()
			if err := dec.Decode(&in); err != nil {
				return p.internalJSONError(fmt.Errorf("%w: invalid portal payload", ErrInvalidInput)), nil
			}
			if strings.TrimSpace(in.CreatedBy) == "" {
				in.CreatedBy = req.Principal.UserID
			}
			rec, tokenStr, err := p.store.CreatePortal(tenantCtx, scope, in)
			if err != nil {
				return p.internalJSONError(err), nil
			}
			payload := p.createLinkPayload(rec, tokenStr)
			payload["record"] = rec
			return wireclient.JSONResponse(http.StatusCreated, payload), nil
		}

	case len(segs) == 2 && segs[0] == "portals" && method == http.MethodGet:
		if err := requireInternalPrincipal(req.Principal, false); err != nil {
			return p.internalJSONError(err), nil
		}
		tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		rec, err := p.store.GetInternalStatus(tenantCtx, scope, segs[1])
		if err != nil {
			return p.internalJSONError(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, rec), nil

	case len(segs) == 3 && segs[0] == "portals" && segs[2] == "revoke" && method == http.MethodPost:
		if err := requireInternalPrincipal(req.Principal, true); err != nil {
			return p.internalJSONError(err), nil
		}
		tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		var in struct {
			RevokedBy string `json:"revoked_by,omitempty"`
			Reason    string `json:"reason,omitempty"`
		}
		if len(bytes.TrimSpace(req.Body)) > 0 {
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return p.internalJSONError(fmt.Errorf("%w: invalid revoke payload", ErrInvalidInput)), nil
			}
		}
		revokedBy := strings.TrimSpace(in.RevokedBy)
		if revokedBy == "" {
			revokedBy = req.Principal.UserID
		}
		rec, err := p.store.RevokePortal(tenantCtx, scope, segs[1], revokedBy, in.Reason)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, rec), nil

	case len(segs) == 3 && segs[0] == "portals" && segs[2] == "whispers" && method == http.MethodPost:
		if err := requireInternalPrincipal(req.Principal, true); err != nil {
			return p.internalJSONError(err), nil
		}
		tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		var in struct {
			Author  string `json:"author,omitempty"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return p.internalJSONError(fmt.Errorf("%w: invalid whisper payload", ErrInvalidInput)), nil
		}
		author := strings.TrimSpace(in.Author)
		if author == "" {
			author = req.Principal.UserID
		}
		w, err := p.store.AddInternalWhisper(tenantCtx, scope, segs[1], author, in.Message)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		return wireclient.JSONResponse(http.StatusCreated, map[string]any{
			"portal_id": segs[1],
			"whisper":   w,
		}), nil

	case len(segs) == 3 && segs[0] == "portals" && segs[2] == "proof" && method == http.MethodGet:
		if err := requireInternalPrincipal(req.Principal, false); err != nil {
			return p.internalJSONError(err), nil
		}
		tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		allowUnsigned := strings.EqualFold(q.Get("allow_unsigned"), "true") || q.Get("allow_unsigned") == "1"
		bundle, err := p.store.ExportProof(tenantCtx, scope, segs[1], allowUnsigned)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, bundle), nil

	case len(segs) == 1 && segs[0] == "disputes" && method == http.MethodGet:
		if err := requireInternalPrincipal(req.Principal, false); err != nil {
			return p.internalJSONError(err), nil
		}
		tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		items, err := p.store.ListDisputes(tenantCtx, scope, q.Get("portal_id"), q.Get("status"))
		if err != nil {
			return p.internalJSONError(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"count":    len(items),
			"disputes": items,
		}), nil

	case len(segs) == 5 && segs[0] == "portals" && segs[2] == "disputes" && segs[4] == "resolve" && method == http.MethodPost:
		if err := requireInternalPrincipal(req.Principal, true); err != nil {
			return p.internalJSONError(err), nil
		}
		tenantCtx, scope, err := appstorekit.WithPrincipalAndTenant(ctx, req.Principal)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		var in struct {
			ResolvedBy     string `json:"resolved_by,omitempty"`
			Note           string `json:"note,omitempty"`
			ResolutionNote string `json:"resolution_note,omitempty"`
		}
		if len(bytes.TrimSpace(req.Body)) > 0 {
			if err := json.Unmarshal(req.Body, &in); err != nil {
				return p.internalJSONError(fmt.Errorf("%w: invalid resolve payload", ErrInvalidInput)), nil
			}
		}
		resolvedBy := strings.TrimSpace(in.ResolvedBy)
		if resolvedBy == "" {
			resolvedBy = req.Principal.UserID
		}
		note := strings.TrimSpace(in.ResolutionNote)
		if note == "" {
			note = strings.TrimSpace(in.Note)
		}
		d, err := p.store.ResolveDispute(tenantCtx, scope, segs[1], segs[3], resolvedBy, note)
		if err != nil {
			return p.internalJSONError(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"portal_id": segs[1],
			"dispute":   d,
		}), nil

	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
	return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
}

// PortalHandler returns a standard net/http.Handler exposing the same guest portal HTML & API routes
// and embedded static assets for standalone hosting or direct browser/httptest access.
func (p *Plugin) PortalHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := make(map[string]string, len(r.Header))
		for k, vals := range r.Header {
			if len(vals) > 0 {
				headers[k] = vals[0]
			}
		}
		if getHeaderFold(headers, "X-Forwarded-For") == "" && getHeaderFold(headers, "X-Real-IP") == "" {
			headers["X-Real-IP"] = stripPort(r.RemoteAddr)
		}

		var bodyBytes []byte
		if r.Body != nil {
			defer r.Body.Close()
			var err error
			bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, maxGuestBodyBytes+1))
			if err != nil {
				writeRawJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
				return
			}
			if len(bodyBytes) > maxGuestBodyBytes {
				writeRawJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
				return
			}
		}

		res, err := p.handleWireHTTP(r.Context(), wireclient.HTTPInvokeParams{
			Method:  r.Method,
			Path:    r.URL.Path,
			Query:   r.URL.RawQuery,
			Headers: headers,
			Body:    json.RawMessage(bodyBytes),
		})
		if err != nil {
			writeRawJSON(w, http.StatusInternalServerError, map[string]string{"error": p.scrub(err.Error())})
			return
		}
		transparentMode := res.Headers[internalTransparentHeader]
		for k, v := range res.Headers {
			if k == internalTransparentHeader {
				continue
			}
			w.Header().Set(k, v)
		}
		w.WriteHeader(res.StatusCode)
		if r.Method == http.MethodHead {
			return
		}
		switch transparentMode {
		case "text":
			var textVal string
			if err := json.Unmarshal(res.Body, &textVal); err == nil {
				_, _ = io.WriteString(w, textVal)
				return
			}
		case "base64":
			var b64Val string
			if err := json.Unmarshal(res.Body, &b64Val); err == nil {
				if raw, decErr := base64.StdEncoding.DecodeString(b64Val); decErr == nil {
					_, _ = w.Write(raw)
					return
				}
			}
		}
		if strings.HasPrefix(strings.ToLower(res.Headers["Content-Type"]), "text/html") {
			var htmlStr string
			if err := json.Unmarshal(res.Body, &htmlStr); err == nil {
				_, _ = io.WriteString(w, htmlStr)
				return
			}
		}
		_, _ = w.Write(res.Body)
	})
}

func htmlWireResponse(status int, htmlBody string) wireclient.HTTPInvokeResult {
	return transparentTextResponse(status, "text/html; charset=utf-8", htmlBody, map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
		"Cache-Control":           "no-store",
		"Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'",
	})
}

func guestJSONError(err error, secrets ...string) wireclient.HTTPInvokeResult {
	code, _, msg := mapGuestError(err)
	return wireclient.JSONResponse(code, map[string]string{
		"error": scrubSecrets(msg, secrets...),
	})
}

func mapGuestError(err error) (int, string, string) {
	switch {
	case errors.Is(err, ErrTokenMissing):
		return http.StatusUnauthorized, "缺少访问令牌", "请使用完整的免登录对账链接访问。"
	case errors.Is(err, ErrTokenMalformed), errors.Is(err, ErrTokenSignature):
		return http.StatusUnauthorized, "访问链接无效", "链接签名校验未通过，请联系发起方重新发送。"
	case errors.Is(err, ErrTokenExpired):
		return http.StatusGone, "对账链接已过期", "该免登录对账链接已超过有效期，请联系发起方重新签发。"
	case errors.Is(err, ErrPortalRevoked):
		return http.StatusGone, "对账链接已撤销", "该免登录对账链接已被发起方撤销，无法继续访问。"
	case errors.Is(err, ErrPortalNotFound):
		return http.StatusNotFound, "单据不存在", "未找到对应的对账单据。"
	case errors.Is(err, ErrPortalLocked):
		return http.StatusConflict, "单据已签认锁定", "该单据已完成电子签认并锁定，不能再修改或重复提交。"
	case errors.Is(err, ErrInvalidInput):
		return http.StatusBadRequest, "提交参数无效", err.Error()
	default:
		return http.StatusInternalServerError, "服务内部错误", "请求处理失败，请稍后重试。"
	}
}

func normalizeHTTPPath(raw string) string {
	p := strings.TrimSpace(raw)
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	p = "/" + strings.TrimLeft(p, "/")
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	return p
}

func extractGuestToken(headers map[string]string, rawQuery string) string {
	if tok := strings.TrimSpace(getHeaderFold(headers, "X-Portal-Token")); tok != "" {
		return tok
	}
	if auth := strings.TrimSpace(getHeaderFold(headers, "Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		if tok := strings.TrimSpace(auth[7:]); tok != "" {
			return tok
		}
	}
	if rawQuery != "" {
		if vals, err := url.ParseQuery(rawQuery); err == nil {
			if tok := strings.TrimSpace(vals.Get("token")); tok != "" {
				return tok
			}
		}
	}
	return ""
}

func extractClientIP(headers map[string]string, fallback string) string {
	if xff := strings.TrimSpace(getHeaderFold(headers, "X-Forwarded-For")); xff != "" {
		if first, _, ok := strings.Cut(xff, ","); ok {
			xff = strings.TrimSpace(first)
		}
		if xff != "" {
			return safeTruncate(xff, 64)
		}
	}
	if xri := strings.TrimSpace(getHeaderFold(headers, "X-Real-IP")); xri != "" {
		return safeTruncate(xri, 64)
	}
	if fallback != "" {
		return safeTruncate(fallback, 64)
	}
	return "unknown"
}

func getHeaderFold(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func stripPort(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if strings.HasPrefix(addr, "[") {
		if end := strings.IndexByte(addr, ']'); end > 0 {
			return addr[1:end]
		}
	}
	if idx := strings.LastIndexByte(addr, ':'); idx > 0 {
		return addr[:idx]
	}
	return addr
}

func writeRawJSON(w http.ResponseWriter, status int, payload any) {
	b, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}
