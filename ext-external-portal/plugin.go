package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const maxGuestBodyBytes = 1 << 20 // 1 MiB

// Config configures the ext-external-portal sidecar plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	HeartbeatInterval time.Duration
	SigningSecret     string
	PublicBaseURL     string
	DefaultTTLHours   int
	DataDir           string
	ExtraStripFields  []string
	Now               func() time.Time
}

// Plugin serves the External Partner Portal tools and guest HTTP endpoints over FDBase ext/wire v2.
type Plugin struct {
	cfg      Config
	manifest *extsdk.ManifestV2
	client   *wireclient.Client
	signer   *PortalTokenSigner
	store    *PortalStore
	now      func() time.Time
}

// NewPlugin validates the embedded manifest and configuration, initializes the store and HMAC signer,
// and wires all 6 portal tools and guest HTTP routes onto the ext/wire v2 client.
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
		cfg.Transport = string(extsdk.TransportReverseWS)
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

	store, err := NewPortalStore(PortalStoreConfig{
		Signer:           signer,
		DataDir:          cfg.DataDir,
		ExtraStripFields: cfg.ExtraStripFields,
		DefaultTTLHours:  cfg.DefaultTTLHours,
		Now:              cfg.Now,
	})
	if err != nil {
		return nil, err
	}

	mCopy := *m
	mCopy.Slug = cfg.Slug
	mCopy.Version = cfg.Version
	if cfg.Endpoint != "" {
		mCopy.Runtime.Endpoint = cfg.Endpoint
	}
	switch cfg.Transport {
	case string(extsdk.TransportUnixSocket):
		mCopy.Runtime.Transport = extsdk.TransportUnixSocket
	case string(extsdk.TransportStreamableHTTP):
		mCopy.Runtime.Transport = extsdk.TransportStreamableHTTP
	default:
		mCopy.Runtime.Transport = extsdk.TransportReverseWS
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
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodPluginHealth,
		},
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("ext-external-portal ready (%d active portal link(s))", p.store.ActiveCount()),
			CheckedAt: p.now().UTC(),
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

// Close releases resources held by the plugin.
func (p *Plugin) Close() {}

// Ready returns a channel closed once plugin.register succeeds.
func (p *Plugin) Ready() <-chan struct{} { return p.client.Ready() }

// ManifestV2 returns the validated embedded ManifestV2.
func (p *Plugin) ManifestV2() *extsdk.ManifestV2 { return p.manifest }

// Dispatch exposes direct ext/wire v2 JSON-RPC dispatch for deterministic unit tests.
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

func (p *Plugin) executeTool(_ context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case ToolPortalCreateLink:
		return p.handleCreateLink(inv.Arguments)
	case ToolPortalRevokeLink:
		return p.handleRevokeLink(inv.Arguments)
	case ToolPortalGetStatus:
		return p.handleGetStatus(inv.Arguments)
	case ToolPortalAddInternalWhisper:
		return p.handleAddInternalWhisper(inv.Arguments)
	case ToolPortalListDisputes:
		return p.handleListDisputes(inv.Arguments)
	case ToolPortalExportProof:
		return p.handleExportProof(inv.Arguments)
	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown portal tool %q", inv.ToolName),
		}
	}
}

func (p *Plugin) handleCreateLink(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in CreatePortalParams
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token)}
	}
	rec, tokenStr, err := p.store.CreatePortal(in)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token), IsError: true}, nil
	}

	portalURL := fmt.Sprintf("%s/portal?token=%s", p.cfg.PublicBaseURL, url.QueryEscape(tokenStr))
	apiURL := fmt.Sprintf("%s/api/portal", p.cfg.PublicBaseURL)
	payload := map[string]any{
		"portal_id":          rec.PortalID,
		"doc_id":             rec.DocID,
		"doc_no":             rec.DocNo,
		"doc_type":           rec.DocType,
		"title":              rec.Title,
		"partner_name":       rec.PartnerName,
		"partner_role":       rec.PartnerRole,
		"status":             rec.Status,
		"token":              tokenStr,
		"portal_url":         portalURL,
		"api_url":            apiURL,
		"expires_at":         rec.ExpiresAt,
		"content_hash":       rec.ContentHash,
		"stripped_fields":    rec.StrippedFields,
		"sanitized_document": rec.SanitizedDocument,
		"sanitized_lines":    rec.SanitizedLines,
	}
	data, _ := json.Marshal(payload)
	summary := fmt.Sprintf("Created login-free portal link %s for %s (%s), stripped %d confidential field(s), expires %s.",
		rec.PortalID, rec.DocNo, rec.PartnerName, len(rec.StrippedFields), rec.ExpiresAt.Format(time.RFC3339))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleRevokeLink(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID  string `json:"portal_id"`
		RevokedBy string `json:"revoked_by,omitempty"`
		Reason    string `json:"reason,omitempty"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token)}
	}
	rec, err := p.store.RevokePortal(in.PortalID, in.RevokedBy, in.Reason)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token), IsError: true}, nil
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

func (p *Plugin) handleGetStatus(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID string `json:"portal_id"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token)}
	}
	rec, err := p.store.GetInternalStatus(in.PortalID)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token), IsError: true}, nil
	}
	data, _ := json.Marshal(rec)
	summary := fmt.Sprintf("Portal %s (%s): status=%s, views=%d, disputes=%d, external_comments=%d, internal_whispers=%d.",
		rec.PortalID, rec.DocNo, rec.Status, rec.AccessCount, len(rec.Disputes), len(rec.ExternalComments), len(rec.InternalWhispers))
	return &extsdk.ToolResult{Content: summary, Data: data}, nil
}

func (p *Plugin) handleAddInternalWhisper(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID string `json:"portal_id"`
		Author   string `json:"author,omitempty"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token)}
	}
	w, err := p.store.AddInternalWhisper(in.PortalID, in.Author, in.Message)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token), IsError: true}, nil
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

func (p *Plugin) handleListDisputes(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID string `json:"portal_id,omitempty"`
		Status   string `json:"status,omitempty"`
	}
	if len(bytes.TrimSpace(rawArgs)) > 0 {
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token)}
		}
	}
	items, err := p.store.ListDisputes(in.PortalID, in.Status)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token), IsError: true}, nil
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

func (p *Plugin) handleExportProof(rawArgs json.RawMessage) (*extsdk.ToolResult, error) {
	var in struct {
		PortalID      string `json:"portal_id"`
		AllowUnsigned bool   `json:"allow_unsigned,omitempty"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token)}
	}
	bundle, err := p.store.ExportProof(in.PortalID, in.AllowUnsigned)
	if err != nil {
		return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token), IsError: true}, nil
	}
	data, _ := json.Marshal(bundle)
	return &extsdk.ToolResult{
		Content: fmt.Sprintf("Exported proof bundle for %s (%s): verified=%v.", bundle.PortalID, bundle.DocNo, bundle.Verified),
		Data:    data,
	}, nil
}

// handleWireHTTP serves external partner APIs and self-contained HTML portal views over ext/wire v2 `http.invoke`.
func (p *Plugin) handleWireHTTP(_ context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	cleanPath := normalizeHTTPPath(req.Path)
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	token := extractGuestToken(req.Headers, req.Query)
	sourceIP := extractClientIP(req.Headers, "")
	userAgent := getHeaderFold(req.Headers, "User-Agent")

	switch {
	case cleanPath == "/healthz" && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":        true,
			"state":          "ready",
			"plugin":         p.cfg.Slug,
			"version":        p.cfg.Version,
			"active_portals": p.store.ActiveCount(),
		}), nil

	case (cleanPath == "/portal" || cleanPath == "/p" || cleanPath == "/view") && method == http.MethodGet:
		view, err := p.store.GetExternalView(token, sourceIP)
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
		view, err := p.store.GetExternalView(token, sourceIP)
		if err != nil {
			return guestJSONError(err, p.cfg.SigningSecret, p.cfg.Token), nil
		}
		return wireclient.JSONResponse(http.StatusOK, view), nil

	case cleanPath == "/api/disputes" && method == http.MethodPost:
		var in ExternalDisputeInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid dispute JSON payload"}), nil
		}
		dispute, status, err := p.store.SubmitDispute(token, in, sourceIP)
		if err != nil {
			return guestJSONError(err, p.cfg.SigningSecret, p.cfg.Token), nil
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
		comment, err := p.store.AddExternalComment(token, in, sourceIP)
		if err != nil {
			return guestJSONError(err, p.cfg.SigningSecret, p.cfg.Token), nil
		}
		return wireclient.JSONResponse(http.StatusCreated, map[string]any{
			"comment": comment,
		}), nil

	case cleanPath == "/api/signoff" && method == http.MethodPost:
		var in ExternalSignoffInput
		if err := json.Unmarshal(req.Body, &in); err != nil {
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid signoff JSON payload"}), nil
		}
		signoff, err := p.store.SignoffPortal(token, in, sourceIP, userAgent)
		if err != nil {
			return guestJSONError(err, p.cfg.SigningSecret, p.cfg.Token), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"status":  StatusSigned,
			"locked":  true,
			"signoff": signoff,
		}), nil

	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "route not found"}), nil
	}
}

// PortalHandler returns a standard net/http.Handler exposing the same guest portal HTML & API routes
// for standalone hosting or direct browser/httptest access.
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
			writeRawJSON(w, http.StatusInternalServerError, map[string]string{"error": scrubSecrets(err.Error(), p.cfg.SigningSecret, p.cfg.Token)})
			return
		}
		for k, v := range res.Headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(res.StatusCode)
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
	// HTTPInvokeResult.Body is json.RawMessage, so HTML is safely JSON-encoded as a UTF-8 string
	// for JSON-RPC 2.0 wire transport while preserving Content-Type: text/html; charset=utf-8.
	encoded, _ := json.Marshal(htmlBody)
	return wireclient.HTTPInvokeResult{
		StatusCode: status,
		Headers: map[string]string{
			"Content-Type":            "text/html; charset=utf-8",
			"X-Content-Type-Options":  "nosniff",
			"Referrer-Policy":         "no-referrer",
			"Cache-Control":           "no-store",
			"Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'",
		},
		Body: json.RawMessage(encoded),
	}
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
