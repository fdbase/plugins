package driver

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

const (
	defaultM365GraphBaseURL = "https://graph.microsoft.com"
	defaultM365AuthBaseURL  = "https://login.microsoftonline.com"
	defaultM365Scope        = "https://graph.microsoft.com/.default"
	defaultM365PageSize     = 50
	defaultM365MaxMessages  = 200
)

var (
	// ErrM365WebhookAuthFailed is returned when clientState verification fails or secret is unconfigured.
	ErrM365WebhookAuthFailed = errors.New("m365_graph: webhook clientState validation failed")
	// ErrM365WebhookTooLarge is returned when an inbound Graph webhook payload exceeds 1 MiB.
	ErrM365WebhookTooLarge = errors.New("m365_graph: webhook payload exceeds 1 MiB limit")
	// ErrM365DeltaExpired signals HTTP 410 Gone from Graph Delta API.
	ErrM365DeltaExpired = errors.New("m365_graph: deltaLink expired (410 Gone)")

	defaultM365EgressDomains = []string{"graph.microsoft.com", "login.microsoftonline.com"}
)

type cachedOAuthToken struct {
	token   string
	expires time.Time
}

// M365GraphOptions configures the pure-Go Microsoft Graph MailSourceDriver.
type M365GraphOptions struct {
	GraphBaseURL    string
	AuthBaseURL     string
	EgressDomains   []string
	HTTPClient      *http.Client
	AllowCustomBase bool // Test-only seam for httptest loopback servers
	MaxMessageBytes int64
	Now             func() time.Time
}

// M365GraphDriver implements MailSourceDriver for Microsoft 365 / Exchange Online via Graph Delta API
// and streaming /$value raw RFC 5322 retrieval (zero full-message RAM buffering).
type M365GraphDriver struct {
	graphBaseURL    string
	authBaseURL     string
	egressDomains   []string
	allowCustomBase bool
	maxMsgBytes     int64
	httpClient      *http.Client
	now             func() time.Time

	tokenMu    sync.Mutex
	tokenCache map[string]cachedOAuthToken
}

// NewM365GraphDriver constructs a hardened Microsoft Graph MailSourceDriver.
func NewM365GraphDriver(opts M365GraphOptions) *M365GraphDriver {
	graphBase := strings.TrimSpace(opts.GraphBaseURL)
	if graphBase == "" {
		graphBase = defaultM365GraphBaseURL
	}
	authBase := strings.TrimSpace(opts.AuthBaseURL)
	if authBase == "" {
		authBase = defaultM365AuthBaseURL
	}
	egress := opts.EgressDomains
	if len(egress) == 0 {
		egress = defaultM365EgressDomains
	}
	maxMsg := opts.MaxMessageBytes
	if maxMsg <= 0 {
		maxMsg = maxCloudRawMessageBytes
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &M365GraphDriver{
		graphBaseURL:    graphBase,
		authBaseURL:     authBase,
		egressDomains:   egress,
		allowCustomBase: opts.AllowCustomBase,
		maxMsgBytes:     maxMsg,
		httpClient:      newHardenedCloudHTTPClient(opts.AllowCustomBase, egress, opts.HTTPClient),
		now:             nowFn,
		tokenCache:      make(map[string]cachedOAuthToken),
	}
}

func (d *M365GraphDriver) Name() string { return "m365_graph" }

func (d *M365GraphDriver) resolveBases() (string, string, error) {
	graphBase, err := validateCloudBaseURL(d.graphBaseURL, d.allowCustomBase, d.egressDomains, "m365 graph_base_url")
	if err != nil {
		return "", "", err
	}
	authBase, err := validateCloudBaseURL(d.authBaseURL, d.allowCustomBase, d.egressDomains, "m365 auth_base_url")
	if err != nil {
		return "", "", err
	}
	return graphBase, authBase, nil
}

func (d *M365GraphDriver) m365UserSegment(acc storage.MailAccount) (string, error) {
	user := configString(acc.Config, "m365_user", "user_principal_name", "mailbox")
	if user == "" {
		user = strings.TrimSpace(acc.EmailAddress)
	}
	if user == "" {
		return "", errors.New("m365_graph: mailbox email_address or config.m365_user is required")
	}
	if strings.EqualFold(user, "me") {
		return "/v1.0/me", nil
	}
	return "/v1.0/users/" + url.PathEscape(user), nil
}

func (d *M365GraphDriver) tokenCacheKey(authBase, tenantID, clientID, secretOrRefresh string) string {
	sum := sha256.Sum256([]byte(secretOrRefresh))
	return authBase + "\x00" + tenantID + "\x00" + clientID + "\x00" + hex.EncodeToString(sum[:])
}

func (d *M365GraphDriver) resolveOAuthCreds(acc storage.MailAccount, creds *TransientCreds) (tenantID, clientID, clientSecret, refreshToken, accessToken string) {
	if creds != nil {
		tenantID = strings.TrimSpace(creds.TenantID)
		clientID = strings.TrimSpace(creds.ClientID)
		clientSecret = strings.TrimSpace(creds.ClientSecret)
		refreshToken = strings.TrimSpace(creds.RefreshToken)
		accessToken = strings.TrimSpace(creds.AccessToken)
	}
	if tenantID == "" {
		tenantID = configString(acc.Config, "tenant_id")
	}
	if clientID == "" {
		clientID = configString(acc.Config, "client_id")
	}
	return tenantID, clientID, clientSecret, refreshToken, accessToken
}

func (d *M365GraphDriver) acquireToken(ctx context.Context, authBase string, acc storage.MailAccount, creds *TransientCreds, forceRefresh bool) (string, bool, time.Duration, error) {
	secrets := collectCredSecrets(creds)
	tenantID, clientID, clientSecret, refreshToken, staticAccess := d.resolveOAuthCreds(acc, creds)

	canExchange := (refreshToken != "" && clientID != "") || (tenantID != "" && clientID != "" && clientSecret != "")
	if staticAccess != "" && (!forceRefresh || !canExchange) {
		return staticAccess, false, 0, nil
	}
	if !canExchange {
		return "", false, 0, errors.New("m365_graph: access_token or OAuth2 client_credentials/refresh_token credentials required")
	}
	if tenantID == "" {
		tenantID = "common"
	}

	cacheSecret := clientSecret + "|" + refreshToken
	cacheKey := d.tokenCacheKey(authBase, tenantID, clientID, cacheSecret)

	d.tokenMu.Lock()
	if forceRefresh {
		delete(d.tokenCache, cacheKey)
	} else if cached, ok := d.tokenCache[cacheKey]; ok && d.now().Add(tokenExpirySkewMargin).Before(cached.expires) {
		tok := cached.token
		d.tokenMu.Unlock()
		return tok, false, 0, nil
	}
	d.tokenMu.Unlock()

	form := url.Values{}
	form.Set("client_id", clientID)
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	if refreshToken != "" {
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", refreshToken)
		form.Set("scope", defaultM365Scope+" offline_access")
	} else {
		form.Set("grant_type", "client_credentials")
		form.Set("scope", defaultM365Scope)
	}

	tokenURL := authBase + "/" + url.PathEscape(tenantID) + "/oauth2/v2.0/token"
	reqCtx, cancel := withCloudMetadataTimeout(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", false, 0, errors.New(scrubDriverSecrets(err.Error(), secrets...))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", false, 0, fmt.Errorf("m365_graph token request failed: %s", scrubDriverSecrets(err.Error(), secrets...))
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		return "", true, parseRetryAfter(resp.Header.Get("Retry-After"), d.now()), nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, 0, fmt.Errorf("m365_graph token HTTP %d: %s", resp.StatusCode, scrubDriverSecrets(string(body), secrets...))
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return "", false, 0, errors.New("m365_graph: invalid token response payload")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 50 * time.Minute
	}

	d.tokenMu.Lock()
	if len(d.tokenCache) >= maxOAuthTokenCacheEntries {
		d.tokenCache = make(map[string]cachedOAuthToken)
	}
	d.tokenCache[cacheKey] = cachedOAuthToken{
		token:   parsed.AccessToken,
		expires: d.now().Add(ttl),
	}
	d.tokenMu.Unlock()
	return parsed.AccessToken, false, 0, nil
}

// doGraphRequest executes an authenticated Graph HTTP request with a single automatic 401 token refresh retry.
func (d *M365GraphDriver) doGraphRequest(
	ctx context.Context,
	authBase string,
	acc storage.MailAccount,
	creds *TransientCreds,
	method string,
	targetURL string,
	headers map[string]string,
) (*http.Response, bool, time.Duration, error) {
	secrets := collectCredSecrets(creds)
	for attempt := 0; attempt < 2; attempt++ {
		tok, rateLimited, retryAfter, err := d.acquireToken(ctx, authBase, acc, creds, attempt == 1)
		if err != nil {
			return nil, false, 0, err
		}
		if rateLimited {
			return nil, true, retryAfter, nil
		}
		req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
		if err != nil {
			return nil, false, 0, errors.New(scrubDriverSecrets(err.Error(), secrets...))
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := d.httpClient.Do(req)
		if err != nil {
			return nil, false, 0, fmt.Errorf("m365_graph request failed: %s", scrubDriverSecrets(err.Error(), append(secrets, tok)...))
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			ra := parseRetryAfter(resp.Header.Get("Retry-After"), d.now())
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return nil, true, ra, nil
		}
		return resp, false, 0, nil
	}
	return nil, false, 0, errors.New("m365_graph: unauthorized after token refresh")
}

// Probe verifies OAuth2 credentials and inbox access on Microsoft Graph.
func (d *M365GraphDriver) Probe(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) (*ProbeResult, error) {
	graphBase, authBase, err := d.resolveBases()
	if err != nil {
		return &ProbeResult{OK: false, Message: err.Error()}, err
	}
	userSeg, err := d.m365UserSegment(acc)
	if err != nil {
		return &ProbeResult{OK: false, Message: err.Error()}, err
	}
	probeURL := graphBase + userSeg + "/mailFolders/inbox?$select=id,displayName"
	reqCtx, cancel := withCloudMetadataTimeout(ctx)
	defer cancel()
	resp, rateLimited, retryAfter, err := d.doGraphRequest(reqCtx, authBase, acc, creds, http.MethodGet, probeURL, map[string]string{"Accept": "application/json"})
	if err != nil {
		return &ProbeResult{OK: false, Message: err.Error()}, err
	}
	if rateLimited {
		msg := fmt.Sprintf("m365_graph rate limited (retry after %s)", retryAfter)
		return &ProbeResult{OK: false, Message: msg}, errors.New(msg)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("m365_graph probe HTTP %d: %s", resp.StatusCode, scrubDriverSecrets(string(body), collectCredSecrets(creds)...))
		return &ProbeResult{OK: false, Message: msg}, errors.New(msg)
	}
	return &ProbeResult{
		OK:           true,
		Capabilities: []string{"GRAPH_DELTA", "GRAPH_MIME_VALUE", "GRAPH_SUBSCRIPTIONS"},
		HasSpecial:   true,
		Message:      "m365 graph probe ok",
	}, nil
}

type m365FolderItem struct {
	ID            string `json:"id"`
	DisplayName   string `json:"displayName"`
	WellKnownName string `json:"wellKnownName"`
}

type m365FolderListResponse struct {
	Value    []m365FolderItem `json:"value"`
	NextLink string           `json:"@odata.nextLink"`
}

// DiscoverFolders enumerates mail folders via Microsoft Graph and classifies special-use roles.
func (d *M365GraphDriver) DiscoverFolders(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) ([]RemoteFolder, error) {
	graphBase, authBase, err := d.resolveBases()
	if err != nil {
		return nil, err
	}
	userSeg, err := d.m365UserSegment(acc)
	if err != nil {
		return nil, err
	}
	nextURL := graphBase + userSeg + "/mailFolders?$top=100&$select=id,displayName,wellKnownName"
	var out []RemoteFolder
	for pages := 0; nextURL != "" && pages < 20; pages++ {
		reqCtx, cancel := withCloudMetadataTimeout(ctx)
		resp, rateLimited, retryAfter, err := d.doGraphRequest(reqCtx, authBase, acc, creds, http.MethodGet, nextURL, map[string]string{"Accept": "application/json"})
		if err != nil {
			cancel()
			return nil, err
		}
		if rateLimited {
			cancel()
			return nil, fmt.Errorf("m365_graph DiscoverFolders rate limited (retry after %s)", retryAfter)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxCloudJSONRespBytes))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("m365_graph mailFolders HTTP %d: %s", resp.StatusCode, scrubDriverSecrets(string(body), collectCredSecrets(creds)...))
		}
		var page m365FolderListResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("m365_graph decode mailFolders: %w", err)
		}
		for _, f := range page.Value {
			if strings.TrimSpace(f.ID) == "" {
				continue
			}
			role, policy := classifyM365Folder(f.WellKnownName, f.DisplayName)
			out = append(out, RemoteFolder{
				RemoteName:  f.ID,
				DisplayName: f.DisplayName,
				Delimiter:   "/",
				SpecialUse:  role,
				SyncPolicy:  policy,
			})
		}
		if strings.TrimSpace(page.NextLink) == "" {
			break
		}
		validatedNext, vErr := validateSameOriginCursorURL(page.NextLink, graphBase, d.allowCustomBase, d.egressDomains, "m365 @odata.nextLink")
		if vErr != nil {
			return nil, vErr
		}
		nextURL = validatedNext
	}
	return out, nil
}

func classifyM365Folder(wellKnown, displayName string) (role, policy string) {
	switch strings.ToLower(strings.TrimSpace(wellKnown)) {
	case "inbox":
		return "inbox", "sync"
	case "sentitems":
		return "sent", "sync"
	case "archive":
		return "archive", "sync"
	case "drafts":
		return "drafts", "skip"
	case "deleteditems":
		return "trash", "skip"
	case "junkemail":
		return "junk", "skip"
	default:
		return ClassifyFolder(nil, displayName, wellKnown)
	}
}

type m365DeltaMessage struct {
	ID                string          `json:"id"`
	InternetMessageID string          `json:"internetMessageId"`
	ConversationID    string          `json:"conversationId"`
	ReceivedDateTime  string          `json:"receivedDateTime"`
	IsRead            bool            `json:"isRead"`
	ParentFolderID    string          `json:"parentFolderId"`
	Removed           json.RawMessage `json:"@removed"`
}

type m365DeltaResponse struct {
	Value     []m365DeltaMessage `json:"value"`
	NextLink  string             `json:"@odata.nextLink"`
	DeltaLink string             `json:"@odata.deltaLink"`
}

// SyncWindow fetches incremental or hot-window mail via Graph Delta API and streams raw RFC 5322
// bytes directly from GET /messages/{id}/$value into onMessage without full-message RAM buffering.
func (d *M365GraphDriver) SyncWindow(
	ctx context.Context,
	req SyncWindowRequest,
	creds *TransientCreds,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
) (*SyncWindowResult, error) {
	graphBase, authBase, err := d.resolveBases()
	if err != nil {
		return nil, err
	}
	userSeg, err := d.m365UserSegment(req.Account)
	if err != nil {
		return nil, err
	}
	folderID := strings.TrimSpace(req.Folder.RemoteName)
	if folderID == "" {
		folderID = "inbox"
	}
	maxMessages := req.MaxMessages
	if maxMessages <= 0 {
		maxMessages = defaultM365MaxMessages
	}

	buildFreshDeltaURL := func() string {
		u := graphBase + userSeg + "/mailFolders/" + url.PathEscape(folderID) +
			"/messages/delta?$select=id,internetMessageId,conversationId,receivedDateTime,isRead,parentFolderId"
		if req.Mode == "hot_window" && !req.HotSince.IsZero() {
			u += "&$filter=" + url.QueryEscape("receivedDateTime ge "+req.HotSince.UTC().Format(time.RFC3339))
		}
		return u
	}

	usedPersistedDelta := false
	nextURL := ""
	if strings.TrimSpace(req.Folder.DeltaLink) != "" && req.Mode != "hot_window" {
		validated, vErr := validateSameOriginCursorURL(req.Folder.DeltaLink, graphBase, d.allowCustomBase, d.egressDomains, "m365 deltaLink")
		if vErr != nil {
			return nil, vErr
		}
		nextURL = validated
		usedPersistedDelta = true
	} else {
		nextURL = buildFreshDeltaURL()
	}

	res := &SyncWindowResult{
		DeltaLink: req.Folder.DeltaLink,
	}

	deltaHeaders := map[string]string{
		"Accept": "application/json",
		"Prefer": fmt.Sprintf("odata.maxpagesize=%d", defaultM365PageSize),
	}

	for nextURL != "" {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		pageCtx, pageCancel := withCloudMetadataTimeout(ctx)
		resp, rateLimited, retryAfter, err := d.doGraphRequest(pageCtx, authBase, req.Account, creds, http.MethodGet, nextURL, deltaHeaders)
		if err != nil {
			pageCancel()
			return res, err
		}
		if rateLimited {
			pageCancel()
			res.RateLimited = true
			res.RetryAfter = retryAfter
			return res, nil
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxCloudJSONRespBytes))
		_ = resp.Body.Close()
		pageCancel()
		if readErr != nil {
			return res, readErr
		}
		// Handle 410 Gone (expired deltaLink) by resetting to a fresh delta baseline once.
		if resp.StatusCode == http.StatusGone && usedPersistedDelta {
			usedPersistedDelta = false
			res.DeltaLink = ""
			nextURL = buildFreshDeltaURL()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return res, fmt.Errorf("m365_graph delta HTTP %d: %s", resp.StatusCode, scrubDriverSecrets(string(body), collectCredSecrets(creds)...))
		}

		var page m365DeltaResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return res, fmt.Errorf("m365_graph decode delta page: %w", err)
		}

		reachedCap := false
		for _, item := range page.Value {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			if len(item.Removed) > 0 || strings.TrimSpace(item.ID) == "" {
				continue
			}
			if res.FetchedCount >= maxMessages {
				reachedCap = true
				break
			}
			rateLim, retryAfter, fetchErr := d.streamMessageMIME(ctx, graphBase, authBase, userSeg, folderID, req.Account, creds, item, onMessage)
			if fetchErr != nil {
				return res, fetchErr
			}
			if rateLim {
				res.RateLimited = true
				res.RetryAfter = retryAfter
				return res, nil
			}
			res.FetchedCount++
		}
		if reachedCap {
			// Do not advance deltaLink past unconsumed items; caller will resume from previous watermark.
			break
		}

		if strings.TrimSpace(page.DeltaLink) != "" {
			validatedDelta, vErr := validateSameOriginCursorURL(page.DeltaLink, graphBase, d.allowCustomBase, d.egressDomains, "m365 @odata.deltaLink")
			if vErr != nil {
				return res, vErr
			}
			res.DeltaLink = validatedDelta
			res.BackfillDone = true
			break
		}
		if strings.TrimSpace(page.NextLink) == "" {
			break
		}
		validatedNext, vErr := validateSameOriginCursorURL(page.NextLink, graphBase, d.allowCustomBase, d.egressDomains, "m365 @odata.nextLink")
		if vErr != nil {
			return res, vErr
		}
		nextURL = validatedNext
	}
	return res, nil
}

func (d *M365GraphDriver) streamMessageMIME(
	ctx context.Context,
	graphBase, authBase, userSeg, folderID string,
	acc storage.MailAccount,
	creds *TransientCreds,
	item m365DeltaMessage,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
) (bool, time.Duration, error) {
	mimeURL := graphBase + userSeg + "/messages/" + url.PathEscape(item.ID) + "/$value"
	resp, rateLimited, retryAfter, err := d.doGraphRequest(ctx, authBase, acc, creds, http.MethodGet, mimeURL, map[string]string{"Accept": "message/rfc822, */*"})
	if err != nil {
		return false, 0, err
	}
	if rateLimited {
		return true, retryAfter, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		// Message deleted between delta page and /$value fetch; skip cleanly.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, 0, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, 0, fmt.Errorf("m365_graph /$value HTTP %d for %s: %s", resp.StatusCode, item.ID, scrubDriverSecrets(string(errBody), collectCredSecrets(creds)...))
	}

	var recvTime time.Time
	if item.ReceivedDateTime != "" {
		if t, tErr := time.Parse(time.RFC3339, item.ReceivedDateTime); tErr == nil {
			recvTime = t.UTC()
		}
	}
	var flags []string
	if item.IsRead {
		flags = append(flags, `\Seen`)
	}
	env := RawMessageEnvelope{
		RemoteFolderID: folderID,
		RemoteMsgID:    item.ID,
		RemoteThreadID: item.ConversationID,
		InternalDate:   recvTime,
		SizeBytes:      resp.ContentLength,
		Flags:          flags,
	}
	limited := io.LimitReader(resp.Body, d.maxMsgBytes+1)
	if onMessage != nil {
		if err := onMessage(ctx, env, limited); err != nil {
			return false, 0, err
		}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return false, 0, nil
}

// --- Microsoft Graph Change Notification Webhook ---

// M365ChangeEvent represents one verified change notification from Microsoft Graph Subscriptions.
type M365ChangeEvent struct {
	SubscriptionID string `json:"subscriptionId"`
	ChangeType     string `json:"changeType"`
	Resource       string `json:"resource"`
	ClientState    string `json:"clientState"`
	TenantID       string `json:"tenantId"`
	ResourceData   struct {
		ID string `json:"id"`
	} `json:"resourceData"`
}

// M365WebhookResult carries either a subscription validation handshake token or verified change events.
type M365WebhookResult struct {
	IsHandshake     bool
	ValidationToken string
	Events          []M365ChangeEvent
}

// ValidateM365Webhook validates either the Graph subscription handshake (?validationToken=...)
// or an inbound change notification payload (fail-closed: expectedClientState MUST be configured
// even for handshakes, constant-time clientState check, <= 1 MiB body).
func ValidateM365Webhook(validationToken, expectedClientState string, body []byte) (*M365WebhookResult, error) {
	if strings.TrimSpace(expectedClientState) == "" {
		return nil, fmt.Errorf("%w: expected clientState not configured", ErrM365WebhookAuthFailed)
	}
	if validationToken != "" {
		if len(validationToken) > 512 || strings.ContainsAny(validationToken, "\r\n\x00<>") {
			return nil, errors.New("m365_graph: invalid validationToken format")
		}
		return &M365WebhookResult{
			IsHandshake:     true,
			ValidationToken: validationToken,
		}, nil
	}
	if int64(len(body)) > maxWebhookBodyBytes {
		return nil, ErrM365WebhookTooLarge
	}
	var payload struct {
		Value []M365ChangeEvent `json:"value"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("m365_graph: invalid webhook json: %w", err)
	}
	if len(payload.Value) == 0 {
		return nil, fmt.Errorf("%w: empty notification value array", ErrM365WebhookAuthFailed)
	}
	expBytes := []byte(expectedClientState)
	for _, ev := range payload.Value {
		if subtle.ConstantTimeCompare([]byte(ev.ClientState), expBytes) != 1 {
			return nil, ErrM365WebhookAuthFailed
		}
	}
	return &M365WebhookResult{Events: payload.Value}, nil
}

// BuildM365SyncJobs translates verified Graph notifications into P100 realtime incremental MailSyncJobs.
func BuildM365SyncJobs(orgID, accountID, folderID string, events []M365ChangeEvent, now time.Time) []storage.MailSyncJob {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	jobs := make([]storage.MailSyncJob, 0, len(events))
	for _, ev := range events {
		payloadRaw, _ := json.Marshal(map[string]string{
			"source":          "m365_webhook",
			"subscription_id": ev.SubscriptionID,
			"change_type":     ev.ChangeType,
			"resource":        ev.Resource,
			"resource_id":     ev.ResourceData.ID,
		})
		dedupe := fmt.Sprintf("m365:%s:%s:%s:%d", accountID, ev.SubscriptionID, ev.ResourceData.ID, now.Unix()/30)
		jobs = append(jobs, storage.MailSyncJob{
			OrgID:          orgID,
			AccountID:      accountID,
			FolderID:       folderID,
			ProviderBucket: "m365_graph",
			JobType:        "incremental",
			Priority:       storage.PriorityRealtime,
			Payload:        payloadRaw,
			DedupeKey:      dedupe,
			RunAfter:       now.UTC(),
		})
	}
	return jobs
}
