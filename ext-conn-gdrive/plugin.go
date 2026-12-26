package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/netsecutil"
	"golang.org/x/sync/singleflight"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultGDriveSlug              = "ext-conn-gdrive"
	defaultGoogleDriveAPIBase      = "https://www.googleapis.com/drive/v3"
	defaultGoogleOAuthTokenURL     = "https://oauth2.googleapis.com/token"
	defaultGoogleDriveReadOnlyScope = "https://www.googleapis.com/auth/drive.readonly"
	maxGDriveRespBytes             = 8 << 20
	maxGDriveInlineTextBytes       = 512 << 10
	maxGDriveTokenCacheSize        = 64
	maxGDriveConcurrentFetches     = 6
	maxFolderDepth                 = 16
)

type cachedGDriveToken struct {
	token   string
	expires time.Time
}

// Config configures the Google Drive KB & Cloud Drive connector sidecar.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "reverse_ws" | "unix_socket" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	APIBaseURL        string
	TokenURL          string
	FDBaseInternalURL string
	VFSUploadURL      string
	VFSHTTPClient     *http.Client
	MaxMediaSizeBytes int64
	HeartbeatInterval time.Duration
	HTTPClient        *http.Client
	AllowCustomBase   bool // test seam for httptest loopback servers
	Now               func() time.Time
}

// Connector implements cap.kb.connector/v1 for Google Drive over ext/wire v2.
type Connector struct {
	cfg        Config
	manifest   *extsdk.ManifestV2
	client     *wireclient.Client
	httpClient *http.Client
	vfsClient  *netsecutil.VFSStreamClient

	tokenMu        sync.Mutex
	tokenCache     map[string]cachedGDriveToken
	rotatedRefresh map[string]string
	tokenFlight    singleflight.Group
}

// NewConnector validates the embedded manifest and builds a Google Drive connector sidecar.
func NewConnector(cfg Config) (*Connector, error) {
	m, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, fmt.Errorf("parse embedded gdrive manifest: %w", err)
	}
	if err := extsdk.ValidateConnectorManifest(m); err != nil {
		return nil, fmt.Errorf("validate gdrive connector manifest: %w", err)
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
	if strings.TrimSpace(cfg.APIBaseURL) == "" {
		cfg.APIBaseURL = defaultGoogleDriveAPIBase
	}
	if strings.TrimSpace(cfg.TokenURL) == "" {
		cfg.TokenURL = defaultGoogleOAuthTokenURL
	}
	if cfg.HeartbeatInterval == 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	hc := newHardenedHTTPClient(cfg.AllowCustomBase, m.Permissions.EgressDomains, cfg.HTTPClient)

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

	vfsOrigin := strings.TrimSpace(cfg.FDBaseInternalURL)
	if vfsOrigin == "" && strings.TrimSpace(cfg.VFSUploadURL) != "" {
		vfsOrigin = netsecutil.DeriveOriginFromEndpoint(cfg.VFSUploadURL)
	}
	if vfsOrigin == "" && strings.TrimSpace(cfg.Endpoint) != "" {
		vfsOrigin = netsecutil.DeriveOriginFromEndpoint(cfg.Endpoint)
	}
	vfsClient := netsecutil.NewVFSStreamClient(vfsOrigin, cfg.Token, 0, cfg.VFSHTTPClient)

	c := &Connector{
		cfg:            cfg,
		manifest:       &mCopy,
		httpClient:     hc,
		vfsClient:      vfsClient,
		rotatedRefresh: make(map[string]string),
	}

	c.client = wireclient.New(wireclient.Config{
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
			extsdk.CapabilityKBConnector,
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodSearchQuery,
			wireclient.MethodResourceResolve,
			wireclient.MethodPluginHealth,
		},
		SearchProvider:    "ext:" + cfg.Slug,
		ResourceProviders: []string{"ext:" + cfg.Slug},
	})

	c.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   "gdrive connector ready",
			CheckedAt: c.cfg.Now(),
		}
	}).HandleTools(extsdk.ConnectorToolSpecs(cfg.Slug), c.executeTool).
		HandleSearch("ext:"+cfg.Slug, c.handleSearch).
		HandleResource([]string{"ext:" + cfg.Slug}, c.handleResolve)

	return c, nil
}

// Run starts the ext/wire v2 sidecar session and releases idle connections on exit.
func (c *Connector) Run(ctx context.Context) error {
	defer c.Close()
	err := c.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases idle outbound HTTP connections.
func (c *Connector) Close() {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

// Dispatch exposes direct wire v2 RPC dispatch for deterministic unit tests.
func (c *Connector) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return c.client.Dispatch(ctx, method, params)
}

func (c *Connector) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case extsdk.ToolConnectorHealthProbe:
		var in extsdk.ConnectorHealthProbeInput
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
			}
		}
		out := c.probeHealth(ctx, in)
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorSyncDelta:
		var in extsdk.ConnectorSyncDeltaInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		if err := in.Validate(); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out, err := c.syncDelta(ctx, in)
		if err != nil {
			secrets := collectSecretValues(in.Secrets)
			return &extsdk.ToolResult{Content: scrubSecrets(err.Error(), secrets...), IsError: true}, nil
		}
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorResolveACL:
		var in extsdk.ConnectorResolveACLInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: scrubSecrets(err.Error())}
		}
		out := c.resolveACL(in)
		raw, _ := json.Marshal(out)
		return &extsdk.ToolResult{Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown tool %q", inv.ToolName)}
	}
}

func (c *Connector) resolveEndpoints() (string, string, error) {
	apiURL, err := validateBaseURL(c.cfg.APIBaseURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "gdrive api_base_url")
	if err != nil {
		return "", "", err
	}
	tokURL, err := validateBaseURL(c.cfg.TokenURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains, "gdrive token_url")
	if err != nil {
		return "", "", err
	}
	return apiURL, tokURL, nil
}

type gdriveTokenResult struct {
	Token              string
	ReauthRequired     bool
	RateLimited        bool
	RateLimitRemaining int
	RateLimitResetAt   *time.Time
}

func gdriveTokenCacheKey(tokenURL string, cfg map[string]any, secrets map[string]string) string {
	h := sha256.New()
	h.Write([]byte(tokenURL))
	for _, k := range []string{"auth_mode", "client_id", "service_account_email", "delegated_subject"} {
		if v, ok := cfg[k].(string); ok {
			h.Write([]byte("\x00" + strings.TrimSpace(v)))
		}
	}
	for _, k := range []string{"client_secret", "refresh_token", "access_token", "service_account_private_key"} {
		h.Write([]byte("\x00" + strings.TrimSpace(secrets[k])))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (c *Connector) invalidateToken(tokenURL string, cfg map[string]any, secrets map[string]string) {
	key := gdriveTokenCacheKey(tokenURL, cfg, secrets)
	c.tokenMu.Lock()
	delete(c.tokenCache, key)
	c.tokenMu.Unlock()
}

// buildServiceAccountAssertion signs a Google OAuth2 RS256 JWT assertion using Go stdlib crypto/rsa.
func buildServiceAccountAssertion(saEmail, pemKey, subject, tokenURL string, now time.Time) (string, error) {
	block, _ := pem.Decode([]byte(strings.ReplaceAll(pemKey, `\n`, "\n")))
	if block == nil {
		return "", errors.New("invalid service_account_private_key PEM block")
	}
	var rsaKey *rsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		var ok bool
		rsaKey, ok = k.(*rsa.PrivateKey)
		if !ok {
			return "", errors.New("service account key is not RSA")
		}
	} else if k1, err1 := x509.ParsePKCS1PrivateKey(block.Bytes); err1 == nil {
		rsaKey = k1
	} else {
		return "", errors.New("unsupported service account private key format")
	}

	headerRaw, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims := map[string]any{
		"iss":   saEmail,
		"scope": defaultGoogleDriveReadOnlyScope,
		"aud":   tokenURL,
		"iat":   now.Unix(),
		"exp":   now.Add(55 * time.Minute).Unix(),
	}
	if strings.TrimSpace(subject) != "" {
		claims["sub"] = strings.TrimSpace(subject)
	}
	claimsRaw, _ := json.Marshal(claims)

	signingInput := base64.RawURLEncoding.EncodeToString(headerRaw) + "." + base64.RawURLEncoding.EncodeToString(claimsRaw)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign service account JWT: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (c *Connector) fetchAccessToken(ctx context.Context, tokenURL string, cfg map[string]any, secrets map[string]string, useCache bool) (gdriveTokenResult, error) {
	now := c.cfg.Now()
	cacheKey := gdriveTokenCacheKey(tokenURL, cfg, secrets)
	if useCache {
		c.tokenMu.Lock()
		if cached, ok := c.tokenCache[cacheKey]; ok && now.Before(cached.expires) {
			c.tokenMu.Unlock()
			return gdriveTokenResult{Token: cached.token}, nil
		}
		c.tokenMu.Unlock()
	}

	doFetch := func() (gdriveTokenResult, error) {
		now := c.cfg.Now()
		if useCache {
			c.tokenMu.Lock()
			if cached, ok := c.tokenCache[cacheKey]; ok && now.Before(cached.expires) {
				c.tokenMu.Unlock()
				return gdriveTokenResult{Token: cached.token}, nil
			}
			c.tokenMu.Unlock()
		}

		secretVals := collectSecretValues(secrets)
		authMode, _ := cfg["auth_mode"].(string)
		saEmail, _ := cfg["service_account_email"].(string)
		saKey := strings.TrimSpace(secrets["service_account_private_key"])
		clientID, _ := cfg["client_id"].(string)
		if strings.TrimSpace(clientID) == "" {
			clientID = secrets["client_id"]
		}
		clientSecret := strings.TrimSpace(secrets["client_secret"])
		refreshToken := strings.TrimSpace(secrets["refresh_token"])
		// Honor any previously provider-rotated refresh_token for this cacheKey.
		if refreshToken != "" {
			c.tokenMu.Lock()
			if rotated := strings.TrimSpace(c.rotatedRefresh[cacheKey]); rotated != "" {
				refreshToken = rotated
				secretVals = append(secretVals, rotated)
			}
			c.tokenMu.Unlock()
		}
		staticAccess := strings.TrimSpace(secrets["access_token"])

		isSA := strings.EqualFold(strings.TrimSpace(authMode), "service_account") || (strings.TrimSpace(saEmail) != "" && saKey != "")

		if !isSA && refreshToken == "" && staticAccess != "" {
			return gdriveTokenResult{Token: staticAccess}, nil
		}

		form := url.Values{}
		if isSA {
			if strings.TrimSpace(saEmail) == "" || saKey == "" {
				return gdriveTokenResult{ReauthRequired: true}, errors.New("gdrive service_account_email and service_account_private_key are required")
			}
			subject, _ := cfg["delegated_subject"].(string)
			assertion, err := buildServiceAccountAssertion(strings.TrimSpace(saEmail), saKey, subject, tokenURL, now)
			if err != nil {
				return gdriveTokenResult{ReauthRequired: true}, errors.New(scrubSecrets(err.Error(), secretVals...))
			}
			form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
			form.Set("assertion", assertion)
		} else {
			if strings.TrimSpace(clientID) == "" || refreshToken == "" {
				return gdriveTokenResult{ReauthRequired: true}, errors.New("gdrive requires (client_id + refresh_token), access_token, or service_account credentials")
			}
			form.Set("grant_type", "refresh_token")
			form.Set("client_id", strings.TrimSpace(clientID))
			if clientSecret != "" {
				form.Set("client_secret", clientSecret)
			}
			form.Set("refresh_token", refreshToken)
		}
		encodedForm := form.Encode()

		makeReq := func() (*http.Request, error) {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(encodedForm))
			if reqErr != nil {
				return nil, reqErr
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return req, nil
		}

		var (
			resp *http.Response
			err  error
		)
		if useCache {
			resp, err = doWithRateLimitRetry(ctx, c.httpClient, makeReq, secretVals...)
		} else {
			var req *http.Request
			req, err = makeReq()
			if err == nil {
				resp, err = c.httpClient.Do(req)
			}
		}
		if err != nil {
			return gdriveTokenResult{}, errors.New(scrubSecrets(err.Error(), secretVals...))
		}
		defer resp.Body.Close()

		remaining, resetAt := parseRateLimitHeaders(resp.Header, now, 100)
		if resp.StatusCode == http.StatusTooManyRequests {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return gdriveTokenResult{
				RateLimited:        true,
				RateLimitRemaining: 0,
				RateLimitResetAt:   resetAt,
			}, errors.New("gdrive token endpoint rate limited (HTTP 429)")
		}

		raw, readErr := readBoundedBody(resp.Body, maxGDriveRespBytes)
		if readErr != nil {
			return gdriveTokenResult{}, errors.New(scrubSecrets(readErr.Error(), secretVals...))
		}

		var parsed struct {
			AccessToken      string `json:"access_token"`
			RefreshToken     string `json:"refresh_token"`
			ExpiresIn        int64  `json:"expires_in"`
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.Unmarshal(raw, &parsed)
		if parsed.AccessToken != "" {
			secretVals = append(secretVals, parsed.AccessToken)
		}
		if parsed.RefreshToken != "" {
			secretVals = append(secretVals, parsed.RefreshToken)
		}
		safeDesc := scrubSecrets(parsed.ErrorDescription, secretVals...)

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
			parsed.Error == "invalid_grant" || parsed.Error == "invalid_client" || parsed.Error == "unauthorized_client" {
			return gdriveTokenResult{ReauthRequired: true}, fmt.Errorf("gdrive authentication failed (%s): %s", parsed.Error, safeDesc)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || strings.TrimSpace(parsed.AccessToken) == "" {
			return gdriveTokenResult{}, fmt.Errorf("gdrive token endpoint returned status=%d error=%s: %s", resp.StatusCode, parsed.Error, safeDesc)
		}

		ttl := time.Duration(parsed.ExpiresIn) * time.Second
		if ttl > 60*time.Second {
			ttl -= 60 * time.Second
		} else if ttl <= 0 {
			ttl = 5 * time.Minute
		}

		c.tokenMu.Lock()
		if c.tokenCache == nil {
			c.tokenCache = make(map[string]cachedGDriveToken)
		}
		if len(c.tokenCache) >= maxGDriveTokenCacheSize {
			for k, v := range c.tokenCache {
				if !now.Before(v.expires) {
					delete(c.tokenCache, k)
				}
			}
			if len(c.tokenCache) >= maxGDriveTokenCacheSize {
				clear(c.tokenCache)
			}
		}
		c.tokenCache[cacheKey] = cachedGDriveToken{
			token:   parsed.AccessToken,
			expires: now.Add(ttl),
		}
		if rotated := strings.TrimSpace(parsed.RefreshToken); rotated != "" {
			if c.rotatedRefresh == nil {
				c.rotatedRefresh = make(map[string]string)
			}
			if len(c.rotatedRefresh) >= maxGDriveTokenCacheSize {
				clear(c.rotatedRefresh)
			}
			c.rotatedRefresh[cacheKey] = rotated
		}
		c.tokenMu.Unlock()

		return gdriveTokenResult{
			Token:              parsed.AccessToken,
			RateLimitRemaining: remaining,
			RateLimitResetAt:   resetAt,
		}, nil
	}

	if !useCache {
		return doFetch()
	}
	v, err, _ := c.tokenFlight.Do(cacheKey, func() (any, error) {
		return doFetch()
	})
	if res, ok := v.(gdriveTokenResult); ok {
		return res, err
	}
	return gdriveTokenResult{}, err
}

func (c *Connector) probeHealth(ctx context.Context, in extsdk.ConnectorHealthProbeInput) extsdk.ConnectorHealthProbeOutput {
	now := c.cfg.Now()
	secretVals := collectSecretValues(in.Secrets)

	apiURL, tokURL, err := c.resolveEndpoints()
	if err != nil {
		return extsdk.ConnectorHealthProbeOutput{
			OK:        false,
			Status:    extsdk.ConnectorStatusError,
			Message:   scrubSecrets(err.Error(), secretVals...),
			CheckedAt: now,
		}
	}

	tokRes, err := c.fetchAccessToken(ctx, tokURL, in.Config, in.Secrets, false)
	if err != nil {
		st := extsdk.ConnectorStatusError
		if tokRes.ReauthRequired {
			st = extsdk.ConnectorStatusReauthRequired
		}
		return extsdk.ConnectorHealthProbeOutput{
			OK:                 false,
			Status:             st,
			ReauthRequired:     tokRes.ReauthRequired,
			RateLimitRemaining: tokRes.RateLimitRemaining,
			RateLimitResetAt:   tokRes.RateLimitResetAt,
			Message:            scrubSecrets(err.Error(), secretVals...),
			CheckedAt:          now,
		}
	}
	secretVals = append(secretVals, tokRes.Token)

	var about struct {
		User struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"user"`
	}
	status, err := c.getJSON(ctx, apiURL+"/about?fields=user(emailAddress)", tokRes.Token, &about, secretVals...)
	if err != nil {
		st := extsdk.ConnectorStatusError
		reauth := status == http.StatusUnauthorized || status == http.StatusForbidden
		if reauth {
			st = extsdk.ConnectorStatusReauthRequired
		}
		return extsdk.ConnectorHealthProbeOutput{
			OK:             false,
			Status:         st,
			ReauthRequired: reauth,
			Message:        scrubSecrets(err.Error(), secretVals...),
			CheckedAt:      now,
		}
	}

	msg := "google drive oauth2 token valid"
	if about.User.EmailAddress != "" {
		msg = fmt.Sprintf("connected to google drive (%s)", about.User.EmailAddress)
	}
	return extsdk.ConnectorHealthProbeOutput{
		OK:                 true,
		Status:             extsdk.ConnectorStatusReady,
		RateLimitRemaining: tokRes.RateLimitRemaining,
		RateLimitResetAt:   tokRes.RateLimitResetAt,
		Message:            msg,
		CheckedAt:          now,
	}
}

type gdriveFileMeta struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	MimeType       string   `json:"mimeType"`
	Size           string   `json:"size"`
	MD5Checksum    string   `json:"md5Checksum"`
	SHA256Checksum string   `json:"sha256Checksum"`
	ModifiedTime   string   `json:"modifiedTime"`
	Version        string   `json:"version"`
	WebViewLink    string   `json:"webViewLink"`
	Parents        []string `json:"parents"`
	Trashed        bool     `json:"trashed"`
}

type gdriveFilesListResponse struct {
	NextPageToken string           `json:"nextPageToken"`
	Files         []gdriveFileMeta `json:"files"`
}

type gdriveInitCursor struct {
	Mode           string `json:"mode"`
	StartPageToken string `json:"start_page_token"`
	FilesPageToken string `json:"files_page_token,omitempty"`
}

func decodeGDriveInitCursor(raw string) (gdriveInitCursor, error) {
	var cur gdriveInitCursor
	if err := json.Unmarshal([]byte(raw), &cur); err != nil {
		return gdriveInitCursor{}, errors.New("invalid google drive initial sync cursor")
	}
	if cur.Mode != "initial" || strings.TrimSpace(cur.StartPageToken) == "" {
		return gdriveInitCursor{}, errors.New("invalid google drive initial sync cursor")
	}
	return cur, nil
}

func (cur gdriveInitCursor) encode() string {
	b, _ := json.Marshal(cur)
	return string(b)
}

type gdriveChangesResponse struct {
	NextPageToken     string `json:"nextPageToken"`
	NewStartPageToken string `json:"newStartPageToken"`
	Changes           []struct {
		FileID  string          `json:"fileId"`
		Removed bool            `json:"removed"`
		File    *gdriveFileMeta `json:"file"`
	} `json:"changes"`
}

type folderNode struct {
	Name    string
	Parents []string
}

func (c *Connector) syncDelta(ctx context.Context, in extsdk.ConnectorSyncDeltaInput) (*extsdk.ConnectorSyncDeltaOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secretVals := collectSecretValues(in.Secrets)

	apiURL, tokURL, err := c.resolveEndpoints()
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	tokRes, err := c.fetchAccessToken(ctx, tokURL, in.Config, in.Secrets, true)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	token := tokRes.Token
	secretVals = append(secretVals, token)

	driveID, _ := in.Config["drive_id"].(string)
	driveID = strings.TrimSpace(driveID)
	if driveID == "" && strings.TrimSpace(in.RootRef) != "" && in.RootRef != "root" {
		driveID = strings.TrimSpace(in.RootRef)
	}

	limit := in.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	prevCursor := strings.TrimSpace(in.Cursor)
	out := &extsdk.ConnectorSyncDeltaOutput{}
	folderCache := make(map[string]folderNode)
	var folderMu sync.Mutex
	var activeFiles []gdriveFileMeta

	if prevCursor == "" || strings.HasPrefix(prevCursor, "{") {
		// Initial full backfill: capture startPageToken BEFORE paginating /drive/v3/files
		// so concurrent mutations during backfill are replayed once we switch to /drive/v3/changes.
		var initCur gdriveInitCursor
		if prevCursor == "" {
			sq := url.Values{}
			sq.Set("supportsAllDrives", "true")
			if driveID != "" {
				sq.Set("driveId", driveID)
			}
			var startOut struct {
				StartPageToken string `json:"startPageToken"`
			}
			status, err := c.getJSON(ctx, apiURL+"/changes/startPageToken?"+sq.Encode(), token, &startOut, secretVals...)
			if err != nil && status == http.StatusUnauthorized {
				c.invalidateToken(tokURL, in.Config, in.Secrets)
				refreshed, rErr := c.fetchAccessToken(ctx, tokURL, in.Config, in.Secrets, false)
				if rErr != nil {
					return nil, errors.New(scrubSecrets(rErr.Error(), secretVals...))
				}
				token = refreshed.Token
				secretVals = append(secretVals, token)
				_, err = c.getJSON(ctx, apiURL+"/changes/startPageToken?"+sq.Encode(), token, &startOut, secretVals...)
			}
			if err != nil {
				return nil, err
			}
			startTok := strings.TrimSpace(startOut.StartPageToken)
			if startTok == "" {
				startTok = "1"
			}
			initCur = gdriveInitCursor{Mode: "initial", StartPageToken: startTok}
		} else {
			var err error
			initCur, err = decodeGDriveInitCursor(prevCursor)
			if err != nil {
				return nil, err
			}
		}

		fq := url.Values{}
		fq.Set("q", "trashed = false")
		fq.Set("pageSize", strconv.Itoa(limit))
		fq.Set("includeItemsFromAllDrives", "true")
		fq.Set("supportsAllDrives", "true")
		if driveID != "" {
			fq.Set("corpora", "drive")
			fq.Set("driveId", driveID)
		}
		if strings.TrimSpace(initCur.FilesPageToken) != "" {
			fq.Set("pageToken", strings.TrimSpace(initCur.FilesPageToken))
		}
		fq.Set("fields", "nextPageToken,files(id,name,mimeType,size,md5Checksum,sha256Checksum,modifiedTime,version,webViewLink,parents,trashed)")
		filesURL := apiURL + "/files?" + fq.Encode()

		var filesResp gdriveFilesListResponse
		status, err := c.getJSON(ctx, filesURL, token, &filesResp, secretVals...)
		if err != nil && status == http.StatusUnauthorized {
			c.invalidateToken(tokURL, in.Config, in.Secrets)
			refreshed, rErr := c.fetchAccessToken(ctx, tokURL, in.Config, in.Secrets, false)
			if rErr != nil {
				return nil, errors.New(scrubSecrets(rErr.Error(), secretVals...))
			}
			token = refreshed.Token
			secretVals = append(secretVals, token)
			if _, retryErr := c.getJSON(ctx, filesURL, token, &filesResp, secretVals...); retryErr != nil {
				return nil, retryErr
			}
		} else if err != nil {
			return nil, err
		}

		nextFilesToken := strings.TrimSpace(filesResp.NextPageToken)
		if nextFilesToken != "" && nextFilesToken != strings.TrimSpace(initCur.FilesPageToken) {
			initCur.FilesPageToken = nextFilesToken
			out.NextCursor = initCur.encode()
			out.HasMore = true
		} else {
			out.NextCursor = strings.TrimSpace(initCur.StartPageToken)
			out.HasMore = false
		}

		out.Items = make([]extsdk.ExternalDocDelta, 0, len(filesResp.Files))
		activeFiles = make([]gdriveFileMeta, 0, len(filesResp.Files))
		for _, f := range filesResp.Files {
			if f.Trashed || strings.TrimSpace(f.ID) == "" {
				continue
			}
			if f.MimeType == "application/vnd.google-apps.folder" {
				folderCache[f.ID] = folderNode{Name: f.Name, Parents: f.Parents}
				continue
			}
			activeFiles = append(activeFiles, f)
		}
	} else {
		pageToken := prevCursor
		q := url.Values{}
		q.Set("pageToken", pageToken)
		q.Set("pageSize", strconv.Itoa(limit))
		q.Set("includeItemsFromAllDrives", "true")
		q.Set("supportsAllDrives", "true")
		if driveID != "" {
			q.Set("driveId", driveID)
		}
		q.Set("fields", "nextPageToken,newStartPageToken,changes(fileId,removed,file(id,name,mimeType,size,md5Checksum,sha256Checksum,modifiedTime,version,webViewLink,parents,trashed))")
		changesURL := apiURL + "/changes?" + q.Encode()

		var changesResp gdriveChangesResponse
		status, err := c.getJSON(ctx, changesURL, token, &changesResp, secretVals...)
		if err != nil && status == http.StatusUnauthorized {
			c.invalidateToken(tokURL, in.Config, in.Secrets)
			refreshed, rErr := c.fetchAccessToken(ctx, tokURL, in.Config, in.Secrets, false)
			if rErr != nil {
				return nil, errors.New(scrubSecrets(rErr.Error(), secretVals...))
			}
			token = refreshed.Token
			secretVals = append(secretVals, token)
			if _, retryErr := c.getJSON(ctx, changesURL, token, &changesResp, secretVals...); retryErr != nil {
				return nil, retryErr
			}
		} else if err != nil {
			return nil, err
		}

		nextCursor := strings.TrimSpace(changesResp.NextPageToken)
		hasMore := nextCursor != ""
		if !hasMore {
			nextCursor = strings.TrimSpace(changesResp.NewStartPageToken)
		}
		if nextCursor == "" {
			nextCursor = pageToken
		}
		if hasMore && nextCursor == prevCursor {
			hasMore = false
		}

		out.Items = make([]extsdk.ExternalDocDelta, 0, len(changesResp.Changes))
		out.NextCursor = nextCursor
		out.HasMore = hasMore

		activeFiles = make([]gdriveFileMeta, 0, len(changesResp.Changes))
		for _, ch := range changesResp.Changes {
			if ch.Removed || ch.File == nil || ch.File.Trashed {
				extID := strings.TrimSpace(ch.FileID)
				if extID == "" && ch.File != nil {
					extID = strings.TrimSpace(ch.File.ID)
				}
				if extID != "" {
					out.DeletedExternalIDs = append(out.DeletedExternalIDs, extID)
				}
				continue
			}
			if ch.File.MimeType == "application/vnd.google-apps.folder" {
				folderCache[ch.File.ID] = folderNode{Name: ch.File.Name, Parents: ch.File.Parents}
				continue
			}
			activeFiles = append(activeFiles, *ch.File)
		}
	}
	if len(activeFiles) == 0 {
		return out, nil
	}

	syncACL := true
	if v, ok := in.Config["sync_acl"].(bool); ok {
		syncACL = v
	}

	results := make([]extsdk.ExternalDocDelta, len(activeFiles))
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
		sem      = make(chan struct{}, min(maxGDriveConcurrentFetches, len(activeFiles)))
	)

fetchLoop:
	for idx, f := range activeFiles {
		if fetchCtx.Err() != nil {
			break fetchLoop
		}
		select {
		case sem <- struct{}{}:
		case <-fetchCtx.Done():
			break fetchLoop
		}
		wg.Add(1)
		go func(i int, file gdriveFileMeta) {
			defer wg.Done()
			defer func() { <-sem }()

			relPath := c.resolveFileRelPath(fetchCtx, apiURL, token, file, folderCache, &folderMu, secretVals...)

			var aclPrincipals []string
			if syncACL {
				var aErr error
				aclPrincipals, aErr = c.fetchFileACLPrincipals(fetchCtx, apiURL, token, file.ID, secretVals...)
				if aErr != nil {
					errOnce.Do(func() { firstErr = aErr; cancelFetch() })
					return
				}
			}

			sizeBytes, _ := strconv.ParseInt(strings.TrimSpace(file.Size), 10, 64)
			if sizeBytes < 0 {
				sizeBytes = 0
			}
			mimeType := strings.TrimSpace(file.MimeType)
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}

			streamURL, exportMime, fileExt := buildGDriveStreamURL(apiURL, file.ID, mimeType)
			var attachments []extsdk.ConnectorAttachmentRef
			if cleanStreamURL, ok := sanitizeAttachmentURL(streamURL, apiURL, c.cfg.AllowCustomBase, c.manifest.Permissions.EgressDomains); ok {
				fname := sanitizePathSegment(file.Name)
				if fname == "" {
					fname = sanitizePathSegment(file.ID)
				}
				if fileExt != "" && !strings.HasSuffix(strings.ToLower(fname), fileExt) {
					fname += fileExt
				}
				attMime := mimeType
				if exportMime != "" {
					attMime = exportMime
				}
				if c.vfsClient != nil && c.vfsClient.PinnedOrigin() != "" {
					if ref, tErr := netsecutil.TransferAuthenticatedAttachment(
						fetchCtx,
						c.httpClient,
						c.vfsClient,
						streamURL,
						"Bearer "+token,
						nil,
						netsecutil.AttachmentUploadMeta{
							SpaceSlug: in.SpaceSlug,
							FileToken: file.ID,
							Filename:  fname,
							MimeType:  attMime,
							ETag:      strings.TrimSpace(file.Version),
							UploadURL: c.cfg.VFSUploadURL,
						},
						c.cfg.MaxMediaSizeBytes,
						secretVals...,
					); tErr == nil {
						attachments = append(attachments, *ref)
					} else {
						attachments = append(attachments, extsdk.ConnectorAttachmentRef{
							StreamURL: cleanStreamURL,
							Filename:  fname,
							MimeType:  attMime,
							SizeBytes: sizeBytes,
						})
					}
				} else {
					attachments = append(attachments, extsdk.ConnectorAttachmentRef{
						StreamURL: cleanStreamURL,
						Filename:  fname,
						MimeType:  attMime,
						SizeBytes: sizeBytes,
					})
				}
			}

			contentMD := ""
			if file.MimeType == "application/vnd.google-apps.document" {
				exportTextURL := fmt.Sprintf("%s/files/%s/export?mimeType=%s", apiURL, url.PathEscape(file.ID), url.QueryEscape("text/plain"))
				if txt, tErr := c.fetchInlineText(fetchCtx, exportTextURL, token, secretVals...); tErr == nil {
					contentMD = txt
				}
			} else if isInlineTextFile(file.Name, mimeType) && sizeBytes <= maxGDriveInlineTextBytes {
				if txt, tErr := c.fetchInlineText(fetchCtx, streamURL, token, secretVals...); tErr == nil {
					contentMD = txt
				}
			}

			fallbackWebURL := "https://drive.google.com/file/d/" + url.PathEscape(file.ID) + "/view"
			extURL := sanitizeExternalURL(file.WebViewLink, fallbackWebURL, apiURL, c.cfg.AllowCustomBase)

			rev := strings.TrimSpace(file.Version)
			if rev == "" {
				rev = strings.TrimSpace(file.MD5Checksum)
			}
			if rev == "" {
				rev = strings.TrimSpace(file.ModifiedTime)
			}
			updatedAt := c.cfg.Now()
			if parsed, pErr := time.Parse(time.RFC3339, file.ModifiedTime); pErr == nil {
				updatedAt = parsed
			}

			meta := map[string]any{
				"source": "gdrive",
			}
			if driveID != "" {
				meta["drive_id"] = driveID
			}
			if file.SHA256Checksum != "" {
				meta["sha256"] = strings.ToLower(strings.TrimSpace(file.SHA256Checksum))
			}

			results[i] = extsdk.ExternalDocDelta{
				ExternalID:      file.ID,
				ExternalRev:     rev,
				Title:           file.Name,
				RelPath:         relPath,
				ExternalURL:     extURL,
				ContentMarkdown: contentMD,
				MimeType:        mimeType,
				Attachments:     attachments,
				ACLPrincipals:   aclPrincipals,
				Metadata:        meta,
				UpdatedAt:       updatedAt,
			}
		}(idx, f)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out.Items = results
	return out, nil
}

func (c *Connector) resolveFileRelPath(ctx context.Context, apiURL, token string, file gdriveFileMeta, cache map[string]folderNode, mu *sync.Mutex, secrets ...string) string {
	cleanName := sanitizePathSegment(file.Name)
	if cleanName == "" {
		cleanName = sanitizePathSegment(file.ID)
	}
	if cleanName == "" {
		cleanName = "file"
	}
	if len(file.Parents) == 0 {
		return cleanName
	}

	var dirs []string
	cur := strings.TrimSpace(file.Parents[0])
	visited := map[string]struct{}{}
	for depth := 0; depth < maxFolderDepth && cur != "" && cur != "root"; depth++ {
		if _, loop := visited[cur]; loop {
			break
		}
		visited[cur] = struct{}{}

		mu.Lock()
		node, ok := cache[cur]
		mu.Unlock()
		if !ok {
			u := fmt.Sprintf("%s/files/%s?supportsAllDrives=true&fields=id,name,parents", apiURL, url.PathEscape(cur))
			var meta struct {
				Name    string   `json:"name"`
				Parents []string `json:"parents"`
			}
			if _, err := c.getJSON(ctx, u, token, &meta, secrets...); err != nil || strings.TrimSpace(meta.Name) == "" {
				break
			}
			node = folderNode{Name: meta.Name, Parents: meta.Parents}
			mu.Lock()
			cache[cur] = node
			mu.Unlock()
		}
		if seg := sanitizePathSegment(node.Name); seg != "" && seg != "." && seg != ".." {
			dirs = append(dirs, seg)
		}
		if len(node.Parents) == 0 {
			break
		}
		cur = strings.TrimSpace(node.Parents[0])
	}

	if len(dirs) == 0 {
		return cleanName
	}
	// Reverse dirs so root-most folder comes first.
	for i, j := 0, len(dirs)-1; i < j; i, j = i+1, j-1 {
		dirs[i], dirs[j] = dirs[j], dirs[i]
	}
	dirs = append(dirs, cleanName)
	return path.Join(dirs...)
}

func buildGDriveStreamURL(apiURL, fileID, mimeType string) (streamURL, exportMime, fileExt string) {
	switch mimeType {
	case "application/vnd.google-apps.document":
		exportMime = "application/pdf"
		fileExt = ".pdf"
		return fmt.Sprintf("%s/files/%s/export?mimeType=%s", apiURL, url.PathEscape(fileID), url.QueryEscape(exportMime)), exportMime, fileExt
	case "application/vnd.google-apps.spreadsheet":
		exportMime = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
		fileExt = ".xlsx"
		return fmt.Sprintf("%s/files/%s/export?mimeType=%s", apiURL, url.PathEscape(fileID), url.QueryEscape(exportMime)), exportMime, fileExt
	case "application/vnd.google-apps.presentation":
		exportMime = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
		fileExt = ".pptx"
		return fmt.Sprintf("%s/files/%s/export?mimeType=%s", apiURL, url.PathEscape(fileID), url.QueryEscape(exportMime)), exportMime, fileExt
	default:
		return fmt.Sprintf("%s/files/%s?alt=media&supportsAllDrives=true", apiURL, url.PathEscape(fileID)), "", ""
	}
}

func isInlineTextFile(filename, mimeType string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	if ext == ".md" || ext == ".markdown" || ext == ".txt" {
		return true
	}
	mt := strings.ToLower(strings.TrimSpace(mimeType))
	return strings.HasPrefix(mt, "text/markdown") || strings.HasPrefix(mt, "text/plain")
}

func (c *Connector) fetchInlineText(ctx context.Context, targetURL, bearerToken string, secrets ...string) (string, error) {
	allSecrets := append([]string{bearerToken}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		return req, nil
	}
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, makeReq, allSecrets...)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("gdrive content stream HTTP %d", resp.StatusCode)
	}
	raw, err := readBoundedBody(resp.Body, maxGDriveInlineTextBytes)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(raw) {
		return "", errors.New("content is not valid UTF-8")
	}
	return string(raw), nil
}

func (c *Connector) fetchFileACLPrincipals(ctx context.Context, apiURL, token, fileID string, secrets ...string) ([]string, error) {
	u := fmt.Sprintf("%s/files/%s/permissions?supportsAllDrives=true&fields=permissions(id,type,emailAddress,domain,role)", apiURL, url.PathEscape(fileID))
	var resp struct {
		Permissions []struct {
			ID           string `json:"id"`
			Type         string `json:"type"` // "user" | "group" | "domain" | "anyone"
			EmailAddress string `json:"emailAddress"`
			Domain       string `json:"domain"`
			Role         string `json:"role"`
		} `json:"permissions"`
	}
	if _, err := c.getJSON(ctx, u, token, &resp, secrets...); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, len(resp.Permissions))
	add := func(p string) {
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, perm := range resp.Permissions {
		switch strings.ToLower(strings.TrimSpace(perm.Type)) {
		case "user":
			if em := strings.ToLower(strings.TrimSpace(perm.EmailAddress)); em != "" {
				add(extsdk.PrincipalPrefixEmail + em)
			}
			if id := strings.TrimSpace(perm.ID); id != "" {
				add(extsdk.PrincipalPrefixExtUser + "gdrive:" + id)
			}
		case "group":
			if em := strings.ToLower(strings.TrimSpace(perm.EmailAddress)); em != "" {
				add(extsdk.PrincipalPrefixExtDept + "gdrive:" + em)
			} else if id := strings.TrimSpace(perm.ID); id != "" {
				add(extsdk.PrincipalPrefixExtDept + "gdrive:" + id)
			}
		case "domain":
			if dom := strings.ToLower(strings.TrimSpace(perm.Domain)); dom != "" {
				add(extsdk.PrincipalPrefixOrg + dom)
			}
		}
	}
	return out, nil
}

func (c *Connector) resolveACL(in extsdk.ConnectorResolveACLInput) *extsdk.ConnectorResolveACLOutput {
	mappings := make([]extsdk.ExternalACLSubjectMapping, 0, len(in.ExternalPrincipals))
	for _, raw := range in.ExternalPrincipals {
		p := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"gdrive:"):
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"gdrive:")
			if extID != "" {
				mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
					ExternalPrincipal: p,
					SubjectType:       "user",
					Provider:          "gdrive",
					ExternalID:        extID,
				})
			}
		case strings.HasPrefix(p, extsdk.PrincipalPrefixExtDept+"gdrive:"):
			extID := strings.TrimPrefix(p, extsdk.PrincipalPrefixExtDept+"gdrive:")
			if extID != "" {
				mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
					ExternalPrincipal: p,
					SubjectType:       "department",
					Provider:          "gdrive",
					ExternalID:        extID,
				})
			}
		case strings.HasPrefix(p, extsdk.PrincipalPrefixEmail):
			em := strings.ToLower(strings.TrimPrefix(p, extsdk.PrincipalPrefixEmail))
			if em != "" {
				mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
					ExternalPrincipal: p,
					SubjectType:       "user",
					Provider:          "gdrive",
					ExternalID:        em,
					Email:             em,
				})
			}
		case strings.HasPrefix(p, extsdk.PrincipalPrefixOrg):
			dom := strings.TrimPrefix(p, extsdk.PrincipalPrefixOrg)
			if dom != "" {
				mappings = append(mappings, extsdk.ExternalACLSubjectMapping{
					ExternalPrincipal: p,
					SubjectType:       "department",
					Provider:          "gdrive",
					ExternalID:        dom,
				})
			}
		}
	}
	return &extsdk.ConnectorResolveACLOutput{Mappings: mappings}
}

func (c *Connector) handleSearch(_ context.Context, _ extsdk.Principal, _ extsdk.SearchQuery) (*extsdk.SearchResponse, error) {
	return &extsdk.SearchResponse{Hits: []extsdk.SearchHit{}}, nil
}

func (c *Connector) handleResolve(_ context.Context, _ extsdk.Principal, rawURI string) (*extsdk.ResolvedResource, error) {
	parsed, err := extsdk.ParseURI(rawURI)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
	}
	return &extsdk.ResolvedResource{
		URI:       parsed.String(),
		Title:     parsed.ResourceID,
		Kind:      parsed.Kind,
		Provider:  parsed.Provider,
		SpaceSlug: parsed.Space,
		MimeType:  "application/octet-stream",
	}, nil
}

func (c *Connector) getJSON(ctx context.Context, targetURL, bearerToken string, dst any, secrets ...string) (int, error) {
	allSecrets := append([]string{bearerToken}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		req.Header.Set("Accept", "application/json")
		return req, nil
	}
	resp, err := doWithRateLimitRetry(ctx, c.httpClient, makeReq, allSecrets...)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, errors.New("google drive HTTP 429 rate limited")
	}

	raw, err := readBoundedBody(resp.Body, maxGDriveRespBytes)
	if err != nil {
		return resp.StatusCode, errors.New(scrubSecrets(err.Error(), allSecrets...))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("google drive HTTP %d: %s", resp.StatusCode, scrubSecrets(string(raw), allSecrets...))
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return resp.StatusCode, fmt.Errorf("decode google drive response: %s", scrubSecrets(err.Error(), allSecrets...))
	}
	return resp.StatusCode, nil
}
