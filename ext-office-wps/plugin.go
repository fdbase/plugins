package main

import (
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultWPSSlug          = "ext-office-wps"
	toolWPSSession          = "office.wps_session"
	toolWPSStatus           = "office.wps_status"
	defaultSessionTTL       = 30 * time.Minute
	defaultStreamTicketTTL  = 5 * time.Minute
	maxWPSUploadBytes       = 64 << 20 // 64 MiB safety ceiling for upload verification
	maxWPSResponseBytes     = 1 << 20
	wpsClockSkewTolerance   = 15 * time.Minute
	headerWebofficeToken    = "X-Weboffice-Token"
	headerWPSDocsDate       = "Wps-Docs-Date"
	headerExpectedSHA256    = "X-Expected-SHA256"
	headerFDBasePluginToken = "X-FDBase-Plugin-Token"
)

var wpsSupportedExtensions = map[string]string{
	".docx": "w",
	".doc":  "w",
	".xlsx": "s",
	".xls":  "s",
	".pptx": "p",
	".ppt":  "p",
	".pdf":  "f",
	".ofd":  "f",
}

// Config configures the WPS WebOffice thin callback adapter sidecar.
type Config struct {
	Slug                string
	Version             string
	Transport           string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint            string
	SocketPath          string
	Token               string
	WPSEndpoint         string
	AppID               string
	AppSecret           string
	CallbackBaseURL     string
	AllowEdit           bool
	WatermarkEnabled    bool
	SessionTTL          time.Duration
	StreamTicketTTL     time.Duration
	HeartbeatInterval   time.Duration
	HTTPClient          *http.Client
	AllowCustomBase     bool // test / enterprise LAN seam for private endpoints
	AllowPrivateVFS     bool // test / local FDBase sidecar VFS stream seam
	MaxCachedFiles      int  // bounded LRU capacity for tracked files (default 4096)
	MaxCachedUsers      int  // bounded LRU capacity for tracked users (default 4096)
	Now                 func() time.Time
}

// WPSSessionInput is the input schema for office.wps_session.
type WPSSessionInput struct {
	FileID           string            `json:"file_id"`
	Filename         string            `json:"filename"`
	Size             int64             `json:"size"`
	Version          int               `json:"version,omitempty"`
	SHA256           string            `json:"sha256,omitempty"`
	UserID           string            `json:"user_id"`
	UserName         string            `json:"user_name"`
	AvatarURL        string            `json:"avatar_url,omitempty"`
	Mode             string            `json:"mode,omitempty"` // "view" | "edit"
	AllowPrint       *bool             `json:"allow_print,omitempty"`
	AllowExport      *bool             `json:"allow_export,omitempty"`
	VFSStreamURL     string            `json:"vfs_stream_url"`
	PluginToken      string            `json:"plugin_token,omitempty"`
	Config           map[string]any    `json:"config,omitempty"`
	Secrets          map[string]string `json:"secrets,omitempty"`
}

// WPSSessionOutput is returned by office.wps_session for iframe mounting.
type WPSSessionOutput struct {
	IframeURL        string    `json:"iframe_url"`
	WebofficeToken   string    `json:"weboffice_token"`
	TokenTTLSeconds  int64     `json:"token_ttl_seconds"`
	FileID           string    `json:"file_id"`
	WPSFileType      string    `json:"wps_file_type"`
	Mode             string    `json:"mode"`
	CanWrite         bool      `json:"can_write"`
	CallbackBaseURL  string    `json:"callback_base_url"`
	WatermarkEnabled bool      `json:"watermark_enabled"`
	ExpiresAt        time.Time `json:"expires_at"`
}

// WPSStatusInput is the input schema for office.wps_status.
type WPSStatusInput struct {
	Config  map[string]any    `json:"config,omitempty"`
	Secrets map[string]string `json:"secrets,omitempty"`
}

// WPSStatusOutput is returned by office.wps_status.
type WPSStatusOutput struct {
	OK                  bool      `json:"ok"`
	Status              string    `json:"status"`
	WPSEndpoint         string    `json:"wps_endpoint,omitempty"`
	CallbackBaseURL     string    `json:"callback_base_url,omitempty"`
	AllowEdit           bool      `json:"allow_edit"`
	WatermarkEnabled    bool      `json:"watermark_enabled"`
	SupportedExtensions []string  `json:"supported_extensions"`
	Message             string    `json:"message"`
	CheckedAt           time.Time `json:"checked_at"`
}

type wpsTokenClaims struct {
	FileID           string `json:"file_id"`
	UserID           string `json:"user_id"`
	UserName         string `json:"user_name"`
	CanWrite         bool   `json:"can_write"`
	AllowPrint       bool   `json:"allow_print"`
	AllowExport      bool   `json:"allow_export"`
	WatermarkEnabled bool   `json:"watermark_enabled"`
	Exp              int64  `json:"exp"`
}

type wpsStreamTicket struct {
	FileID string `json:"file_id"`
	Exp    int64  `json:"exp"`
}

type wpsFileRecord struct {
	ID           string
	Name         string
	Version      int
	Size         int64
	SHA256       string
	CreateTime   int64
	ModifyTime   int64
	CreatorID    string
	ModifierID   string
	VFSStreamURL string
	PluginToken  string
}

type wpsUserRecord struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatar_url"`
}

type resolvedWPSRuntimeConfig struct {
	WPSEndpoint      string
	AppID            string
	AppSecret        string
	CallbackBaseURL  string
	AllowEdit        bool
	WatermarkEnabled bool
}

const (
	defaultMaxWPSFiles = 4096
	defaultMaxWPSUsers = 4096
)

type wpsFileLRUEntry struct {
	key string
	rec *wpsFileRecord
}

type wpsUserLRUEntry struct {
	key string
	rec wpsUserRecord
}

// Adapter implements the WPS WebOffice thin callback sidecar over ext/wire v2 + HTTP v3 callbacks.
type Adapter struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	vfsClient  *http.Client

	mu        sync.RWMutex
	runtime   resolvedWPSRuntimeConfig
	maxFiles  int
	maxUsers  int
	files     map[string]*list.Element // value: *wpsFileLRUEntry
	filesLRU  *list.List
	users     map[string]*list.Element // value: *wpsUserLRUEntry
	usersLRU  *list.List
}

// NewAdapter builds a configured WPS WebOffice thin callback adapter.
func NewAdapter(cfg Config) (*Adapter, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded wps manifest: %w", err)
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
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = defaultSessionTTL
	}
	if cfg.StreamTicketTTL <= 0 {
		cfg.StreamTicketTTL = defaultStreamTicketTTL
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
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

	maxFiles := cfg.MaxCachedFiles
	if maxFiles <= 0 {
		maxFiles = defaultMaxWPSFiles
	}
	maxUsers := cfg.MaxCachedUsers
	if maxUsers <= 0 {
		maxUsers = defaultMaxWPSUsers
	}

	a := &Adapter{
		cfg:        cfg,
		manifest:   &mCopy,
		httpClient: newHardenedHTTPClient(cfg.AllowCustomBase, cfg.HTTPClient),
		vfsClient:  newHardenedHTTPClient(cfg.AllowCustomBase || cfg.AllowPrivateVFS, cfg.HTTPClient),
		runtime: resolvedWPSRuntimeConfig{
			WPSEndpoint:      strings.TrimRight(strings.TrimSpace(cfg.WPSEndpoint), "/"),
			AppID:            strings.TrimSpace(cfg.AppID),
			AppSecret:        strings.TrimSpace(cfg.AppSecret),
			CallbackBaseURL:  strings.TrimRight(strings.TrimSpace(cfg.CallbackBaseURL), "/"),
			AllowEdit:        cfg.AllowEdit,
			WatermarkEnabled: cfg.WatermarkEnabled,
		},
		maxFiles: maxFiles,
		maxUsers: maxUsers,
		files:    make(map[string]*list.Element),
		filesLRU: list.New(),
		users:    make(map[string]*list.Element),
		usersLRU: list.New(),
	}

	a.client = wireclient.New(wireclient.Config{
		Slug:              cfg.Slug,
		Version:           cfg.Version,
		Transport:         cfg.Transport,
		Endpoint:          cfg.Endpoint,
		SocketPath:        cfg.SocketPath,
		Token:             cfg.Token,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Reconnect:         true,
		Manifest:          &mCopy,
		Capabilities: []string{
			"cap.office.preview/v1",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodPluginHealth,
		},
	})

	a.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "wps weboffice callback adapter ready",
			CheckedAt: a.cfg.Now(),
		}
	}).HandleTools(wpsToolSpecs(cfg.Slug), a.executeTool)

	return a, nil
}

func wpsToolSpecs(slug string) []extsdk.ToolSpec {
	return []extsdk.ToolSpec{
		{
			Name:           toolWPSSession,
			Title:          "Create WPS WebOffice Session",
			Description:    "Mint a signed X-Weboffice-Token and iframe launch URL for viewing or editing a VFS file in WPS WebOffice.",
			PluginSlug:     slug,
			RiskLevel:      extsdk.RiskL1,
			ReadOnly:       false,
			RequiredScopes: []string{"vfs:read"},
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"file_id", "filename", "user_id", "vfs_stream_url"},
				"properties": map[string]any{
					"file_id":        map[string]any{"type": "string"},
					"filename":       map[string]any{"type": "string"},
					"size":           map[string]any{"type": "integer"},
					"version":        map[string]any{"type": "integer"},
					"sha256":         map[string]any{"type": "string"},
					"user_id":        map[string]any{"type": "string"},
					"user_name":      map[string]any{"type": "string"},
					"mode":           map[string]any{"type": "string", "enum": []string{"view", "edit"}},
					"vfs_stream_url": map[string]any{"type": "string", "format": "uri"},
				},
			},
		},
		{
			Name:           toolWPSStatus,
			Title:          "Check WPS WebOffice Status",
			Description:    "Verify WPS WebOffice endpoint configuration, reachability, and edit/watermark capabilities.",
			PluginSlug:     slug,
			RiskLevel:      extsdk.RiskL0,
			ReadOnly:       true,
			RequiredScopes: []string{"vfs:read"},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

// Run starts the ext/wire v2 sidecar session.
func (a *Adapter) Run(ctx context.Context) error {
	defer a.Close()
	err := a.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases idle outbound HTTP connections.
func (a *Adapter) Close() {
	if a.httpClient != nil {
		a.httpClient.CloseIdleConnections()
	}
	if a.vfsClient != nil {
		a.vfsClient.CloseIdleConnections()
	}
}

// ManifestV2 returns the validated ManifestV2 for this plugin.
func (a *Adapter) ManifestV2() *extsdk.ManifestV2 { return a.manifest }

// Dispatch exposes direct wire v2 RPC dispatch for deterministic unit tests.
func (a *Adapter) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return a.client.Dispatch(ctx, method, params)
}

func (a *Adapter) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case toolWPSSession:
		var in WPSSessionInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := a.createSession(in)
		if err != nil {
			secrets := collectSecretValues(in.Secrets, in.PluginToken, a.currentRuntimeConfig().AppSecret)
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), secrets...), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case toolWPSStatus:
		var in WPSStatusInput
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
			}
		}
		out := a.checkStatus(ctx, in)
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown tool %q", inv.ToolName)}
	}
}

func (a *Adapter) currentRuntimeConfig() resolvedWPSRuntimeConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.runtime
}

func (a *Adapter) resolveRuntimeConfig(cfg map[string]any, secrets map[string]string) (resolvedWPSRuntimeConfig, error) {
	base := a.currentRuntimeConfig()
	if v, ok := cfg["wps_endpoint"].(string); ok && strings.TrimSpace(v) != "" {
		base.WPSEndpoint = strings.TrimSpace(v)
	}
	if v, ok := cfg["app_id"].(string); ok && strings.TrimSpace(v) != "" {
		base.AppID = strings.TrimSpace(v)
	}
	if v, ok := cfg["callback_base_url"].(string); ok && strings.TrimSpace(v) != "" {
		base.CallbackBaseURL = strings.TrimSpace(v)
	}
	if v, ok := cfg["allow_edit"].(bool); ok {
		base.AllowEdit = v
	}
	if v, ok := cfg["watermark_enabled"].(bool); ok {
		base.WatermarkEnabled = v
	}
	if v := strings.TrimSpace(secrets["app_secret"]); v != "" {
		base.AppSecret = v
	}

	if base.WPSEndpoint == "" {
		return base, errors.New("wps_endpoint is required")
	}
	cleanWPS, err := validateEndpointURL(base.WPSEndpoint, a.cfg.AllowCustomBase, "wps_endpoint")
	if err != nil {
		return base, err
	}
	base.WPSEndpoint = cleanWPS

	if base.CallbackBaseURL == "" {
		return base, errors.New("callback_base_url is required")
	}
	cleanCB, err := validateEndpointURL(base.CallbackBaseURL, a.cfg.AllowCustomBase || a.cfg.AllowPrivateVFS, "callback_base_url")
	if err != nil {
		return base, err
	}
	base.CallbackBaseURL = cleanCB

	if base.AppID == "" {
		return base, errors.New("app_id is required")
	}
	if base.AppSecret == "" {
		return base, errors.New("app_secret is required")
	}

	a.mu.Lock()
	a.runtime = base
	a.mu.Unlock()
	return base, nil
}

func (a *Adapter) createSession(in WPSSessionInput) (*WPSSessionOutput, error) {
	rc, err := a.resolveRuntimeConfig(in.Config, in.Secrets)
	if err != nil {
		return nil, err
	}

	fileID := strings.TrimSpace(in.FileID)
	if fileID == "" || strings.ContainsAny(fileID, "/\\ \t\r\n") {
		return nil, errors.New("invalid file_id")
	}
	filename := sanitizeFilename(in.Filename)
	ext := strings.ToLower(filepath.Ext(filename))
	wpsType, ok := wpsSupportedExtensions[ext]
	if !ok {
		return nil, fmt.Errorf("unsupported file extension %q for WPS WebOffice", ext)
	}
	userID := strings.TrimSpace(in.UserID)
	if userID == "" {
		return nil, errors.New("user_id is required")
	}
	userName := strings.TrimSpace(in.UserName)
	if userName == "" {
		userName = userID
	}

	vfsURL, err := validateStreamURL(in.VFSStreamURL, a.cfg.AllowCustomBase || a.cfg.AllowPrivateVFS, "vfs_stream_url")
	if err != nil {
		return nil, err
	}

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = "view"
	}
	if mode != "view" && mode != "edit" {
		return nil, fmt.Errorf("invalid mode %q: expected view or edit", mode)
	}
	if mode == "edit" && !rc.AllowEdit {
		return nil, errors.New("online editing is disabled by configuration (allow_edit=false)")
	}
	if mode == "edit" && (ext == ".pdf" || ext == ".ofd") {
		return nil, fmt.Errorf("fixed-layout format %q only supports view mode", ext)
	}
	canWrite := mode == "edit" && rc.AllowEdit

	allowPrint := true
	if in.AllowPrint != nil {
		allowPrint = *in.AllowPrint
	}
	allowExport := true
	if in.AllowExport != nil {
		allowExport = *in.AllowExport
	}

	now := a.cfg.Now()
	expiresAt := now.Add(a.cfg.SessionTTL)

	version := in.Version
	if version <= 0 {
		version = 1
	}
	size := in.Size
	if size < 0 {
		size = 0
	}

	a.mu.Lock()
	if elem, exists := a.files[fileID]; exists {
		a.filesLRU.MoveToFront(elem)
		existing := elem.Value.(*wpsFileLRUEntry).rec
		existing.Name = filename
		if in.Size > 0 {
			existing.Size = size
		}
		if in.Version > existing.Version {
			existing.Version = in.Version
		}
		if strings.TrimSpace(in.SHA256) != "" {
			existing.SHA256 = strings.TrimSpace(in.SHA256)
		}
		existing.VFSStreamURL = vfsURL
		if strings.TrimSpace(in.PluginToken) != "" {
			existing.PluginToken = strings.TrimSpace(in.PluginToken)
		}
	} else {
		rec := &wpsFileRecord{
			ID:           fileID,
			Name:         filename,
			Version:      version,
			Size:         size,
			SHA256:       strings.TrimSpace(in.SHA256),
			CreateTime:   now.Unix(),
			ModifyTime:   now.Unix(),
			CreatorID:    userID,
			ModifierID:   userID,
			VFSStreamURL: vfsURL,
			PluginToken:  strings.TrimSpace(in.PluginToken),
		}
		elem := a.filesLRU.PushFront(&wpsFileLRUEntry{key: fileID, rec: rec})
		a.files[fileID] = elem
		for a.filesLRU.Len() > a.maxFiles {
			oldest := a.filesLRU.Back()
			if oldest == nil {
				break
			}
			a.filesLRU.Remove(oldest)
			delete(a.files, oldest.Value.(*wpsFileLRUEntry).key)
		}
	}
	uRec := wpsUserRecord{
		ID:        userID,
		Name:      userName,
		AvatarURL: strings.TrimSpace(in.AvatarURL),
	}
	if elem, exists := a.users[userID]; exists {
		a.usersLRU.MoveToFront(elem)
		elem.Value.(*wpsUserLRUEntry).rec = uRec
	} else {
		elem := a.usersLRU.PushFront(&wpsUserLRUEntry{key: userID, rec: uRec})
		a.users[userID] = elem
		for a.usersLRU.Len() > a.maxUsers {
			oldest := a.usersLRU.Back()
			if oldest == nil {
				break
			}
			a.usersLRU.Remove(oldest)
			delete(a.users, oldest.Value.(*wpsUserLRUEntry).key)
		}
	}
	a.mu.Unlock()

	claims := wpsTokenClaims{
		FileID:           fileID,
		UserID:           userID,
		UserName:         userName,
		CanWrite:         canWrite,
		AllowPrint:       allowPrint,
		AllowExport:      allowExport,
		WatermarkEnabled: rc.WatermarkEnabled,
		Exp:              expiresAt.Unix(),
	}
	signedToken, err := signSignedPayload(claims, rc.AppSecret)
	if err != nil {
		return nil, fmt.Errorf("sign weboffice token: %w", err)
	}

	q := url.Values{}
	q.Set("_w_appid", rc.AppID)
	q.Set("_w_mode", mode)
	if rc.WatermarkEnabled {
		q.Set("_w_watermark", "1")
	}
	// Never embed X-Weboffice-Token or app_secret in the iframe URL query.
	iframeURL := fmt.Sprintf("%s/office/%s/%s?%s", rc.WPSEndpoint, wpsType, url.PathEscape(fileID), q.Encode())

	return &WPSSessionOutput{
		IframeURL:        iframeURL,
		WebofficeToken:   signedToken,
		TokenTTLSeconds:  int64(a.cfg.SessionTTL.Seconds()),
		FileID:           fileID,
		WPSFileType:      wpsType,
		Mode:             mode,
		CanWrite:         canWrite,
		CallbackBaseURL:  rc.CallbackBaseURL,
		WatermarkEnabled: rc.WatermarkEnabled,
		ExpiresAt:        expiresAt,
	}, nil
}

func (a *Adapter) checkStatus(ctx context.Context, in WPSStatusInput) WPSStatusOutput {
	now := a.cfg.Now()
	exts := supportedWPSExtensionsList()
	rc, err := a.resolveRuntimeConfig(in.Config, in.Secrets)
	secretVals := collectSecretValues(in.Secrets, rc.AppSecret)
	if err != nil {
		return WPSStatusOutput{
			OK:                  false,
			Status:              "misconfigured",
			WPSEndpoint:         rc.WPSEndpoint,
			CallbackBaseURL:     rc.CallbackBaseURL,
			AllowEdit:           rc.AllowEdit,
			WatermarkEnabled:    rc.WatermarkEnabled,
			SupportedExtensions: exts,
			Message:             scrubSecrets(err.Error(), secretVals...),
			CheckedAt:           now,
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rc.WPSEndpoint+"/healthz", nil)
	if err != nil {
		return WPSStatusOutput{
			OK:                  false,
			Status:              "error",
			WPSEndpoint:         rc.WPSEndpoint,
			CallbackBaseURL:     rc.CallbackBaseURL,
			AllowEdit:           rc.AllowEdit,
			WatermarkEnabled:    rc.WatermarkEnabled,
			SupportedExtensions: exts,
			Message:             scrubSecrets(err.Error(), secretVals...),
			CheckedAt:           now,
		}
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return WPSStatusOutput{
			OK:                  false,
			Status:              "unreachable",
			WPSEndpoint:         rc.WPSEndpoint,
			CallbackBaseURL:     rc.CallbackBaseURL,
			AllowEdit:           rc.AllowEdit,
			WatermarkEnabled:    rc.WatermarkEnabled,
			SupportedExtensions: exts,
			Message:             scrubSecrets(err.Error(), secretVals...),
			CheckedAt:           now,
		}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return WPSStatusOutput{
			OK:                  false,
			Status:              "unhealthy",
			WPSEndpoint:         rc.WPSEndpoint,
			CallbackBaseURL:     rc.CallbackBaseURL,
			AllowEdit:           rc.AllowEdit,
			WatermarkEnabled:    rc.WatermarkEnabled,
			SupportedExtensions: exts,
			Message:             fmt.Sprintf("wps_endpoint health probe returned HTTP %d", resp.StatusCode),
			CheckedAt:           now,
		}
	}

	return WPSStatusOutput{
		OK:                  true,
		Status:              "ready",
		WPSEndpoint:         rc.WPSEndpoint,
		CallbackBaseURL:     rc.CallbackBaseURL,
		AllowEdit:           rc.AllowEdit,
		WatermarkEnabled:    rc.WatermarkEnabled,
		SupportedExtensions: exts,
		Message:             "WPS WebOffice adapter and endpoint healthy",
		CheckedAt:           now,
	}
}

func supportedWPSExtensionsList() []string {
	out := make([]string, 0, len(wpsSupportedExtensions))
	for ext := range wpsSupportedExtensions {
		out = append(out, ext)
	}
	sort.Strings(out)
	return out
}

func signSignedPayload(payload any, secret string) (string, error) {
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("signing secret is empty")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(encoded))
	sig := hex.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func verifySignedPayload(token, secret string, dst any) error {
	if strings.TrimSpace(token) == "" || strings.TrimSpace(secret) == "" {
		return errors.New("missing token or signing secret")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return errors.New("malformed signed token")
	}
	gotSig, err := hex.DecodeString(parts[1])
	if err != nil {
		return errors.New("invalid token signature encoding")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0]))
	wantSig := mac.Sum(nil)
	if !hmac.Equal(gotSig, wantSig) {
		return errors.New("token signature mismatch")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return errors.New("invalid token payload encoding")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return errors.New("invalid token payload JSON")
	}
	return nil
}
