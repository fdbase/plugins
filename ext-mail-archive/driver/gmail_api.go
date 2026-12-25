package driver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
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

	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

const (
	defaultGmailAPIBaseURL  = "https://gmail.googleapis.com"
	defaultGmailAuthBaseURL = "https://oauth2.googleapis.com"
	defaultGmailMaxMessages = 200
)

var (
	// ErrGmailWebhookAuthFailed is returned when Pub/Sub push verification fails or secret is unconfigured.
	ErrGmailWebhookAuthFailed = errors.New("gmail_api: webhook token validation failed")
	// ErrGmailWebhookTooLarge is returned when an inbound Pub/Sub push payload exceeds 1 MiB.
	ErrGmailWebhookTooLarge = errors.New("gmail_api: webhook payload exceeds 1 MiB limit")

	defaultGmailEgressDomains = []string{"gmail.googleapis.com", "oauth2.googleapis.com"}
)

// flexInt64 unmarshals either a JSON number (12345) or a JSON string ("12345").
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*f = flexInt64(v)
		return nil
	}
	var v int64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	*f = flexInt64(v)
	return nil
}

// GmailAPIOptions configures the pure-Go Gmail REST API MailSourceDriver.
type GmailAPIOptions struct {
	APIBaseURL      string
	AuthBaseURL     string
	EgressDomains   []string
	HTTPClient      *http.Client
	AllowCustomBase bool // Test-only seam for httptest loopback servers
	MaxMessageBytes int64
	Now             func() time.Time
}

// GmailAPIDriver implements MailSourceDriver for Google Workspace / Gmail using
// History API delta sync, 404 expired-history fallback to 30-day hot sync, and streaming
// base64url raw RFC 5322 decoding (zero full-message RAM buffering).
type GmailAPIDriver struct {
	apiBaseURL      string
	authBaseURL     string
	egressDomains   []string
	allowCustomBase bool
	maxMsgBytes     int64
	httpClient      *http.Client
	now             func() time.Time

	tokenMu    sync.Mutex
	tokenCache map[string]cachedOAuthToken
}

// NewGmailAPIDriver constructs a hardened Gmail REST API MailSourceDriver.
func NewGmailAPIDriver(opts GmailAPIOptions) *GmailAPIDriver {
	apiBase := strings.TrimSpace(opts.APIBaseURL)
	if apiBase == "" {
		apiBase = defaultGmailAPIBaseURL
	}
	authBase := strings.TrimSpace(opts.AuthBaseURL)
	if authBase == "" {
		authBase = defaultGmailAuthBaseURL
	}
	egress := opts.EgressDomains
	if len(egress) == 0 {
		egress = defaultGmailEgressDomains
	}
	maxMsg := opts.MaxMessageBytes
	if maxMsg <= 0 {
		maxMsg = maxCloudRawMessageBytes
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &GmailAPIDriver{
		apiBaseURL:      apiBase,
		authBaseURL:     authBase,
		egressDomains:   egress,
		allowCustomBase: opts.AllowCustomBase,
		maxMsgBytes:     maxMsg,
		httpClient:      newHardenedCloudHTTPClient(opts.AllowCustomBase, egress, opts.HTTPClient),
		now:             nowFn,
		tokenCache:      make(map[string]cachedOAuthToken),
	}
}

func (d *GmailAPIDriver) Name() string { return "gmail_api" }

func (d *GmailAPIDriver) resolveBases() (string, string, error) {
	apiBase, err := validateCloudBaseURL(d.apiBaseURL, d.allowCustomBase, d.egressDomains, "gmail api_base_url")
	if err != nil {
		return "", "", err
	}
	authBase, err := validateCloudBaseURL(d.authBaseURL, d.allowCustomBase, d.egressDomains, "gmail auth_base_url")
	if err != nil {
		return "", "", err
	}
	return apiBase, authBase, nil
}

func (d *GmailAPIDriver) gmailUserSegment(acc storage.MailAccount) string {
	user := configString(acc.Config, "gmail_user", "user_id")
	if user == "" {
		user = strings.TrimSpace(acc.EmailAddress)
	}
	if user == "" {
		user = "me"
	}
	return "/gmail/v1/users/" + url.PathEscape(user)
}

func (d *GmailAPIDriver) tokenCacheKey(authBase, clientID, refreshToken string) string {
	sum := sha256.Sum256([]byte(refreshToken))
	return authBase + "\x00" + clientID + "\x00" + hex.EncodeToString(sum[:])
}

func (d *GmailAPIDriver) acquireToken(ctx context.Context, authBase string, acc storage.MailAccount, creds *TransientCreds, forceRefresh bool) (string, bool, time.Duration, error) {
	secrets := collectCredSecrets(creds)
	var clientID, clientSecret, refreshToken, staticAccess string
	if creds != nil {
		clientID = strings.TrimSpace(creds.ClientID)
		clientSecret = strings.TrimSpace(creds.ClientSecret)
		refreshToken = strings.TrimSpace(creds.RefreshToken)
		staticAccess = strings.TrimSpace(creds.AccessToken)
	}
	if clientID == "" {
		clientID = configString(acc.Config, "client_id")
	}

	canRefresh := refreshToken != "" && clientID != ""
	if staticAccess != "" && (!forceRefresh || !canRefresh) {
		return staticAccess, false, 0, nil
	}
	if !canRefresh {
		return "", false, 0, errors.New("gmail_api: access_token or OAuth2 refresh_token + client_id required")
	}

	cacheKey := d.tokenCacheKey(authBase, clientID, refreshToken)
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
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", clientID)
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	form.Set("refresh_token", refreshToken)

	tokenURL := authBase + "/token"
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
		return "", false, 0, fmt.Errorf("gmail_api token request failed: %s", scrubDriverSecrets(err.Error(), secrets...))
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		return "", true, parseRetryAfter(resp.Header.Get("Retry-After"), d.now()), nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, 0, fmt.Errorf("gmail_api token HTTP %d: %s", resp.StatusCode, scrubDriverSecrets(string(body), secrets...))
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return "", false, 0, errors.New("gmail_api: invalid token response payload")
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

func (d *GmailAPIDriver) doGmailRequest(
	ctx context.Context,
	authBase string,
	acc storage.MailAccount,
	creds *TransientCreds,
	targetURL string,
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
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, false, 0, errors.New(scrubDriverSecrets(err.Error(), secrets...))
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")

		resp, err := d.httpClient.Do(req)
		if err != nil {
			return nil, false, 0, fmt.Errorf("gmail_api request failed: %s", scrubDriverSecrets(err.Error(), append(secrets, tok)...))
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
	return nil, false, 0, errors.New("gmail_api: unauthorized after token refresh")
}

type gmailProfileResp struct {
	EmailAddress string    `json:"emailAddress"`
	HistoryID    flexInt64 `json:"historyId"`
}

func (d *GmailAPIDriver) fetchProfile(ctx context.Context, apiBase, authBase, userSeg string, acc storage.MailAccount, creds *TransientCreds) (*gmailProfileResp, bool, time.Duration, error) {
	reqCtx, cancel := withCloudMetadataTimeout(ctx)
	defer cancel()
	resp, rateLimited, retryAfter, err := d.doGmailRequest(reqCtx, authBase, acc, creds, apiBase+userSeg+"/profile")
	if err != nil {
		return nil, false, 0, err
	}
	if rateLimited {
		return nil, true, retryAfter, nil
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if readErr != nil {
		return nil, false, 0, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, 0, fmt.Errorf("gmail_api profile HTTP %d: %s", resp.StatusCode, scrubDriverSecrets(string(body), collectCredSecrets(creds)...))
	}
	var prof gmailProfileResp
	if err := json.Unmarshal(body, &prof); err != nil {
		return nil, false, 0, fmt.Errorf("gmail_api decode profile: %w", err)
	}
	return &prof, false, 0, nil
}

// Probe validates Google OAuth2 credentials and reads the mailbox profile & current historyId.
func (d *GmailAPIDriver) Probe(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) (*ProbeResult, error) {
	apiBase, authBase, err := d.resolveBases()
	if err != nil {
		return &ProbeResult{OK: false, Message: err.Error()}, err
	}
	userSeg := d.gmailUserSegment(acc)
	prof, rateLimited, retryAfter, err := d.fetchProfile(ctx, apiBase, authBase, userSeg, acc, creds)
	if err != nil {
		return &ProbeResult{OK: false, Message: err.Error()}, err
	}
	if rateLimited {
		msg := fmt.Sprintf("gmail_api rate limited (retry after %s)", retryAfter)
		return &ProbeResult{OK: false, Message: msg}, errors.New(msg)
	}
	return &ProbeResult{
		OK:           true,
		Capabilities: []string{"GMAIL_HISTORY_API", "GMAIL_RAW_RFC822", "GMAIL_PUBSUB_PUSH"},
		HasSpecial:   true,
		Message:      fmt.Sprintf("gmail probe ok (historyId=%d)", int64(prof.HistoryID)),
	}, nil
}

// DiscoverFolders lists Gmail system and user labels normalized to FDBase folder roles.
func (d *GmailAPIDriver) DiscoverFolders(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) ([]RemoteFolder, error) {
	apiBase, authBase, err := d.resolveBases()
	if err != nil {
		return nil, err
	}
	userSeg := d.gmailUserSegment(acc)
	reqCtx, cancel := withCloudMetadataTimeout(ctx)
	defer cancel()
	resp, rateLimited, retryAfter, err := d.doGmailRequest(reqCtx, authBase, acc, creds, apiBase+userSeg+"/labels")
	if err != nil {
		return nil, err
	}
	if rateLimited {
		return nil, fmt.Errorf("gmail_api DiscoverFolders rate limited (retry after %s)", retryAfter)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxCloudJSONRespBytes))
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gmail_api labels HTTP %d: %s", resp.StatusCode, scrubDriverSecrets(string(body), collectCredSecrets(creds)...))
	}
	var parsed struct {
		Labels []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"labels"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gmail_api decode labels: %w", err)
	}
	out := make([]RemoteFolder, 0, len(parsed.Labels))
	for _, lb := range parsed.Labels {
		if strings.TrimSpace(lb.ID) == "" {
			continue
		}
		role, policy := classifyGmailLabel(lb.ID, lb.Name)
		out = append(out, RemoteFolder{
			RemoteName:  lb.ID,
			DisplayName: lb.Name,
			Delimiter:   "/",
			SpecialUse:  role,
			SyncPolicy:  policy,
		})
	}
	return out, nil
}

func classifyGmailLabel(id, name string) (role, policy string) {
	switch strings.ToUpper(strings.TrimSpace(id)) {
	case "INBOX":
		return "inbox", "sync"
	case "SENT":
		return "sent", "sync"
	case "DRAFT":
		return "drafts", "skip"
	case "TRASH":
		return "trash", "skip"
	case "SPAM":
		return "junk", "skip"
	case "ALL":
		return "archive", "sync"
	default:
		if strings.HasPrefix(strings.ToUpper(id), "CATEGORY_") {
			return "custom", "skip"
		}
		return ClassifyFolder(nil, name, id)
	}
}

type gmailMsgRef struct {
	ID       string
	ThreadID string
}

// SyncWindow executes either Gmail History API incremental sync (with automatic 404 expired-history
// fallback to a 30-day hot sync) or hot-window initial sync, streaming each raw RFC 5322 message via
// base64url decoding directly into onMessage without buffering the entire message in RAM.
func (d *GmailAPIDriver) SyncWindow(
	ctx context.Context,
	req SyncWindowRequest,
	creds *TransientCreds,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
) (*SyncWindowResult, error) {
	apiBase, authBase, err := d.resolveBases()
	if err != nil {
		return nil, err
	}
	userSeg := d.gmailUserSegment(req.Account)
	folderID := strings.TrimSpace(req.Folder.RemoteName)
	maxMessages := req.MaxMessages
	if maxMessages <= 0 {
		maxMessages = defaultGmailMaxMessages
	}

	res := &SyncWindowResult{
		HistoryID: req.Folder.HistoryID,
	}

	var refs []gmailMsgRef
	pendingHistoryID := req.Folder.HistoryID
	truncated := false
	needHotFallback := req.Folder.HistoryID <= 0 || req.Mode == "hot_window"

	if !needHotFallback {
		histRefs, newHistID, histTruncated, expired, rateLim, retryAfter, hErr := d.listHistoryAdded(ctx, apiBase, authBase, userSeg, folderID, req.Folder.HistoryID, maxMessages, req.Account, creds)
		if hErr != nil {
			return res, hErr
		}
		if rateLim {
			res.RateLimited = true
			res.RetryAfter = retryAfter
			return res, nil
		}
		if expired {
			needHotFallback = true
		} else {
			refs = histRefs
			truncated = histTruncated
			if newHistID > pendingHistoryID {
				pendingHistoryID = newHistID
			}
		}
	}

	if needHotFallback {
		prof, rateLim, retryAfter, pErr := d.fetchProfile(ctx, apiBase, authBase, userSeg, req.Account, creds)
		if pErr != nil {
			return res, pErr
		}
		if rateLim {
			res.RateLimited = true
			res.RetryAfter = retryAfter
			return res, nil
		}
		hotSince := req.HotSince
		if hotSince.IsZero() {
			hotSince = d.now().Add(-30 * 24 * time.Hour)
		}
		hotRefs, hotTruncated, rl2, ra2, mErr := d.listHotWindowMessages(ctx, apiBase, authBase, userSeg, folderID, hotSince, maxMessages, req.Account, creds)
		if mErr != nil {
			return res, mErr
		}
		if rl2 {
			res.RateLimited = true
			res.RetryAfter = ra2
			return res, nil
		}
		refs = hotRefs
		truncated = hotTruncated
		if int64(prof.HistoryID) > 0 {
			pendingHistoryID = int64(prof.HistoryID)
		}
	}

	for _, ref := range refs {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		rateLim, retryAfter, fErr := d.streamRawMessage(ctx, apiBase, authBase, userSeg, folderID, req.Account, creds, ref, onMessage)
		if fErr != nil {
			return res, fErr
		}
		if rateLim {
			res.RateLimited = true
			res.RetryAfter = retryAfter
			return res, nil
		}
		res.FetchedCount++
	}
	// Advance HistoryID ONLY after every message in this batch streamed cleanly without error or 429.
	if !truncated || pendingHistoryID > req.Folder.HistoryID {
		res.HistoryID = pendingHistoryID
	}
	res.BackfillDone = !truncated
	return res, nil
}

func (d *GmailAPIDriver) listHistoryAdded(
	ctx context.Context,
	apiBase, authBase, userSeg, folderID string,
	startHistoryID int64,
	maxMessages int,
	acc storage.MailAccount,
	creds *TransientCreds,
) ([]gmailMsgRef, int64, bool, bool, bool, time.Duration, error) {
	seen := make(map[string]struct{})
	var refs []gmailMsgRef
	lastCompletedHistoryID := startHistoryID
	pageToken := ""
	var finalTopHistoryID int64

	for page := 0; page < 50; page++ {
		q := url.Values{}
		q.Set("startHistoryId", strconv.FormatInt(startHistoryID, 10))
		q.Set("historyTypes", "messageAdded")
		if folderID != "" && !strings.EqualFold(folderID, "ALL") {
			q.Set("labelId", folderID)
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		u := apiBase + userSeg + "/history?" + q.Encode()
		reqCtx, cancel := withCloudMetadataTimeout(ctx)
		resp, rateLim, retryAfter, err := d.doGmailRequest(reqCtx, authBase, acc, creds, u)
		if err != nil {
			cancel()
			return nil, lastCompletedHistoryID, false, false, false, 0, err
		}
		if rateLim {
			cancel()
			return nil, lastCompletedHistoryID, false, false, true, retryAfter, nil
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxCloudJSONRespBytes))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			return nil, lastCompletedHistoryID, false, false, false, 0, readErr
		}
		if resp.StatusCode == http.StatusNotFound {
			// Gmail History ID expired (> ~7 days or out of retention): signal graceful 30-day fallback.
			return nil, lastCompletedHistoryID, false, true, false, 0, nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, lastCompletedHistoryID, false, false, false, 0, fmt.Errorf("gmail_api history HTTP %d: %s", resp.StatusCode, scrubDriverSecrets(string(body), collectCredSecrets(creds)...))
		}
		var parsed struct {
			History []struct {
				ID            flexInt64 `json:"id"`
				MessagesAdded []struct {
					Message struct {
						ID       string `json:"id"`
						ThreadID string `json:"threadId"`
					} `json:"message"`
				} `json:"messagesAdded"`
			} `json:"history"`
			NextPageToken string    `json:"nextPageToken"`
			HistoryID     flexInt64 `json:"historyId"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, lastCompletedHistoryID, false, false, false, 0, fmt.Errorf("gmail_api decode history: %w", err)
		}
		if int64(parsed.HistoryID) > finalTopHistoryID {
			finalTopHistoryID = int64(parsed.HistoryID)
		}
		for _, h := range parsed.History {
			// Collect unique new messages belonging to this history record.
			var recordNew []gmailMsgRef
			recordSeen := make(map[string]struct{})
			for _, added := range h.MessagesAdded {
				id := strings.TrimSpace(added.Message.ID)
				if id == "" {
					continue
				}
				if _, dup := seen[id]; dup {
					continue
				}
				if _, dup := recordSeen[id]; dup {
					continue
				}
				recordSeen[id] = struct{}{}
				recordNew = append(recordNew, gmailMsgRef{ID: id, ThreadID: added.Message.ThreadID})
			}

			// If adding this entire history record would overflow maxMessages, stop cleanly BEFORE it
			// (unless refs is still empty, in which case take up to maxMessages without advancing cursor past h).
			if len(refs)+len(recordNew) > maxMessages {
				if len(refs) == 0 {
					for _, m := range recordNew[:maxMessages] {
						seen[m.ID] = struct{}{}
						refs = append(refs, m)
					}
				}
				return refs, lastCompletedHistoryID, true, false, false, 0, nil
			}
			for _, m := range recordNew {
				seen[m.ID] = struct{}{}
				refs = append(refs, m)
			}
			if int64(h.ID) > lastCompletedHistoryID {
				lastCompletedHistoryID = int64(h.ID)
			}
		}
		if strings.TrimSpace(parsed.NextPageToken) == "" {
			if finalTopHistoryID > lastCompletedHistoryID {
				lastCompletedHistoryID = finalTopHistoryID
			}
			return refs, lastCompletedHistoryID, false, false, false, 0, nil
		}
		pageToken = parsed.NextPageToken
	}
	return refs, lastCompletedHistoryID, true, false, false, 0, nil
}

func (d *GmailAPIDriver) listHotWindowMessages(
	ctx context.Context,
	apiBase, authBase, userSeg, folderID string,
	hotSince time.Time,
	maxMessages int,
	acc storage.MailAccount,
	creds *TransientCreds,
) ([]gmailMsgRef, bool, bool, time.Duration, error) {
	var refs []gmailMsgRef
	seen := make(map[string]struct{})
	pageToken := ""

	for page := 0; page < 50 && len(refs) < maxMessages; page++ {
		q := url.Values{}
		q.Set("q", fmt.Sprintf("after:%d", hotSince.UTC().Unix()))
		rem := maxMessages - len(refs)
		if rem > 100 {
			rem = 100
		}
		q.Set("maxResults", strconv.Itoa(rem))
		if folderID != "" && !strings.EqualFold(folderID, "ALL") {
			q.Set("labelIds", folderID)
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		u := apiBase + userSeg + "/messages?" + q.Encode()
		reqCtx, cancel := withCloudMetadataTimeout(ctx)
		resp, rateLim, retryAfter, err := d.doGmailRequest(reqCtx, authBase, acc, creds, u)
		if err != nil {
			cancel()
			return nil, false, false, 0, err
		}
		if rateLim {
			cancel()
			return nil, false, true, retryAfter, nil
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxCloudJSONRespBytes))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			return nil, false, false, 0, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, false, false, 0, fmt.Errorf("gmail_api messages list HTTP %d: %s", resp.StatusCode, scrubDriverSecrets(string(body), collectCredSecrets(creds)...))
		}
		var parsed struct {
			Messages []struct {
				ID       string `json:"id"`
				ThreadID string `json:"threadId"`
			} `json:"messages"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, false, false, 0, fmt.Errorf("gmail_api decode messages list: %w", err)
		}
		for _, m := range parsed.Messages {
			id := strings.TrimSpace(m.ID)
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			refs = append(refs, gmailMsgRef{ID: id, ThreadID: m.ThreadID})
			if len(refs) >= maxMessages {
				if strings.TrimSpace(parsed.NextPageToken) != "" {
					return refs, true, false, 0, nil
				}
				return refs, false, false, 0, nil
			}
		}
		if strings.TrimSpace(parsed.NextPageToken) == "" {
			return refs, false, false, 0, nil
		}
		pageToken = parsed.NextPageToken
	}
	return refs, true, false, 0, nil
}

func (d *GmailAPIDriver) streamRawMessage(
	ctx context.Context,
	apiBase, authBase, userSeg, folderID string,
	acc storage.MailAccount,
	creds *TransientCreds,
	ref gmailMsgRef,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
) (bool, time.Duration, error) {
	u := apiBase + userSeg + "/messages/" + url.PathEscape(ref.ID) + "?format=raw"
	resp, rateLim, retryAfter, err := d.doGmailRequest(ctx, authBase, acc, creds, u)
	if err != nil {
		return false, 0, err
	}
	if rateLim {
		return true, retryAfter, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, 0, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return false, 0, fmt.Errorf("gmail_api get message HTTP %d for %s: %s", resp.StatusCode, ref.ID, scrubDriverSecrets(string(errBody), collectCredSecrets(creds)...))
	}

	env := RawMessageEnvelope{
		RemoteFolderID: folderID,
		RemoteMsgID:    ref.ID,
		RemoteThreadID: ref.ThreadID,
	}

	// Stream the JSON response directly so the potentially multi-MB "raw" base64url payload is
	// decoded on the fly into onMessage without ever allocating the full message in RAM.
	rawB64Reader, err := scanGmailRawJSONToField(bufio.NewReaderSize(resp.Body, 32<<10), &env, d.maxMsgBytes)
	if err != nil {
		return false, 0, fmt.Errorf("gmail_api stream raw %s: %w", ref.ID, err)
	}
	decoded := io.LimitReader(base64.NewDecoder(base64.RawURLEncoding, rawB64Reader), d.maxMsgBytes+1)
	if onMessage != nil {
		if err := onMessage(ctx, env, decoded); err != nil {
			return false, 0, err
		}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return false, 0, nil
}

// scanGmailRawJSONToField streams a top-level Gmail message JSON object, capturing metadata fields
// encountered before "raw" and returning a bounded io.Reader positioned at the start of the base64url
// value inside "raw":"...".
func scanGmailRawJSONToField(br *bufio.Reader, env *RawMessageEnvelope, maxRawDecodedBytes int64) (io.Reader, error) {
	b, err := skipJSONWhitespace(br)
	if err != nil {
		return nil, err
	}
	if b != '{' {
		return nil, fmt.Errorf("expected JSON object, got %q", b)
	}
	for {
		b, err := skipJSONWhitespace(br)
		if err != nil {
			return nil, err
		}
		if b == '}' {
			return nil, errors.New(`missing "raw" field in Gmail message payload`)
		}
		if b == ',' {
			b, err = skipJSONWhitespace(br)
			if err != nil {
				return nil, err
			}
		}
		if b != '"' {
			return nil, fmt.Errorf("expected JSON key quote, got %q", b)
		}
		key, err := readShortJSONString(br, 256)
		if err != nil {
			return nil, err
		}
		colon, err := skipJSONWhitespace(br)
		if err != nil || colon != ':' {
			return nil, errors.New("expected ':' after JSON key")
		}
		if key == "raw" {
			q, err := skipJSONWhitespace(br)
			if err != nil || q != '"' {
				return nil, errors.New(`expected string value for "raw" field`)
			}
			maxEncoded := ((maxRawDecodedBytes+2)/3)*4 + 64
			return &jsonBase64StringReader{br: br, remaining: maxEncoded}, nil
		}
		// Read small metadata field or skip unknown value.
		valBytes, err := readSmallJSONValue(br, 64<<10)
		if err != nil {
			return nil, err
		}
		switch key {
		case "id":
			var s string
			if json.Unmarshal(valBytes, &s) == nil && s != "" {
				env.RemoteMsgID = s
			}
		case "threadId":
			var s string
			if json.Unmarshal(valBytes, &s) == nil && s != "" {
				env.RemoteThreadID = s
			}
		case "internalDate":
			var ms flexInt64
			if json.Unmarshal(valBytes, &ms) == nil && ms > 0 {
				env.InternalDate = time.UnixMilli(int64(ms)).UTC()
			}
		case "sizeEstimate":
			var sz flexInt64
			if json.Unmarshal(valBytes, &sz) == nil && sz > 0 {
				env.SizeBytes = int64(sz)
			}
		case "labelIds":
			var labels []string
			if json.Unmarshal(valBytes, &labels) == nil {
				isUnread := false
				for _, lb := range labels {
					if strings.EqualFold(lb, "UNREAD") {
						isUnread = true
						break
					}
				}
				if !isUnread {
					env.Flags = append(env.Flags, `\Seen`)
				}
			}
		}
	}
}

func skipJSONWhitespace(br *bufio.Reader) (byte, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return 0, err
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return b, nil
		}
	}
}

func readShortJSONString(br *bufio.Reader, maxLen int) (string, error) {
	var buf bytes.Buffer
	buf.WriteByte('"')
	escaped := false
	for buf.Len() <= maxLen {
		b, err := br.ReadByte()
		if err != nil {
			return "", err
		}
		buf.WriteByte(b)
		if escaped {
			escaped = false
			continue
		}
		if b == '\\' {
			escaped = true
			continue
		}
		if b == '"' {
			var s string
			if err := json.Unmarshal(buf.Bytes(), &s); err != nil {
				return "", err
			}
			return s, nil
		}
	}
	return "", errors.New("json key exceeds limit")
}

func readSmallJSONValue(br *bufio.Reader, maxLen int) ([]byte, error) {
	first, err := skipJSONWhitespace(br)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteByte(first)
	switch first {
	case '"':
		escaped := false
		for buf.Len() <= maxLen {
			b, err := br.ReadByte()
			if err != nil {
				return nil, err
			}
			buf.WriteByte(b)
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
				continue
			}
			if b == '"' {
				return buf.Bytes(), nil
			}
		}
		return nil, errors.New("json string value exceeds limit")
	case '{', '[':
		depth := 1
		inStr := false
		escaped := false
		for depth > 0 && buf.Len() <= maxLen {
			b, err := br.ReadByte()
			if err != nil {
				return nil, err
			}
			buf.WriteByte(b)
			if inStr {
				if escaped {
					escaped = false
				} else if b == '\\' {
					escaped = true
				} else if b == '"' {
					inStr = false
				}
				continue
			}
			switch b {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
		if depth != 0 {
			return nil, errors.New("nested json value exceeds limit")
		}
		return buf.Bytes(), nil
	default:
		// Number, bool, null: read until delimiter.
		for buf.Len() <= maxLen {
			b, err := br.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return buf.Bytes(), nil
				}
				return nil, err
			}
			if b == ',' || b == '}' || b == ']' || b == ' ' || b == '\t' || b == '\r' || b == '\n' {
				_ = br.UnreadByte()
				return buf.Bytes(), nil
			}
			buf.WriteByte(b)
		}
		return nil, errors.New("json primitive exceeds limit")
	}
}

// jsonBase64StringReader streams base64url bytes out of a JSON string value,
// normalizing standard '+'/'/' to '-'/'_' and stripping '=' padding so RawURLEncoding accepts all variants.
// Any premature EOF (before closing '"') or underlying I/O error is preserved and returned (never masked as io.EOF).
type jsonBase64StringReader struct {
	br        *bufio.Reader
	remaining int64
	done      bool
	err       error
}

func (r *jsonBase64StringReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	n := 0
	for n < len(p) {
		if r.remaining <= 0 {
			r.done = true
			r.err = errors.New("gmail_api: raw message exceeds maximum encoded size")
			return n, r.err
		}
		b, err := r.br.ReadByte()
		if err != nil {
			r.done = true
			if errors.Is(err, io.EOF) {
				r.err = io.ErrUnexpectedEOF
			} else {
				r.err = err
			}
			return n, r.err
		}
		if b == '"' {
			r.done = true
			r.err = io.EOF
			if n > 0 {
				return n, nil
			}
			return 0, io.EOF
		}
		if b == '\\' {
			// Handle escaped characters like \/ in JSON strings.
			next, nErr := r.br.ReadByte()
			if nErr != nil {
				r.done = true
				if errors.Is(nErr, io.EOF) {
					r.err = io.ErrUnexpectedEOF
				} else {
					r.err = nErr
				}
				return n, r.err
			}
			b = next
		}
		r.remaining--
		if b == '=' || b == '\r' || b == '\n' || b == ' ' {
			continue
		}
		if b == '+' {
			b = '-'
		} else if b == '/' {
			b = '_'
		}
		p[n] = b
		n++
	}
	return n, nil
}

// --- Gmail Pub/Sub Push Webhook ---

// GmailPushNotification represents a verified Gmail Watch push event decoded from Cloud Pub/Sub.
type GmailPushNotification struct {
	EmailAddress string `json:"emailAddress"`
	HistoryID    int64  `json:"historyId"`
	MessageID    string `json:"messageId"`
	Subscription string `json:"subscription"`
}

// ParseGmailPubSubPush verifies the shared webhook token (fail-closed, constant-time) and decodes
// a Google Cloud Pub/Sub Push envelope (<= 1 MiB) containing base64-encoded {emailAddress, historyId}.
func ParseGmailPubSubPush(providedToken, expectedToken string, body []byte) (*GmailPushNotification, error) {
	if strings.TrimSpace(expectedToken) == "" {
		return nil, fmt.Errorf("%w: expected token not configured", ErrGmailWebhookAuthFailed)
	}
	tok := strings.TrimSpace(providedToken)
	if strings.HasPrefix(strings.ToLower(tok), "bearer ") {
		tok = strings.TrimSpace(tok[7:])
	}
	if subtle.ConstantTimeCompare([]byte(tok), []byte(expectedToken)) != 1 {
		return nil, ErrGmailWebhookAuthFailed
	}
	if int64(len(body)) > maxWebhookBodyBytes {
		return nil, ErrGmailWebhookTooLarge
	}
	var env struct {
		Message struct {
			Data      string `json:"data"`
			MessageID string `json:"messageId"`
		} `json:"message"`
		Subscription string `json:"subscription"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("gmail_api: invalid pubsub json: %w", err)
	}
	if strings.TrimSpace(env.Message.Data) == "" {
		return nil, errors.New("gmail_api: pubsub message.data is empty")
	}
	decoded, err := decodeFlexibleBase64(env.Message.Data)
	if err != nil {
		return nil, fmt.Errorf("gmail_api: decode pubsub message.data: %w", err)
	}
	var inner struct {
		EmailAddress string    `json:"emailAddress"`
		HistoryID    flexInt64 `json:"historyId"`
	}
	if err := json.Unmarshal(decoded, &inner); err != nil {
		return nil, fmt.Errorf("gmail_api: decode pubsub inner payload: %w", err)
	}
	if strings.TrimSpace(inner.EmailAddress) == "" || int64(inner.HistoryID) <= 0 {
		return nil, errors.New("gmail_api: pubsub notification missing emailAddress or historyId")
	}
	return &GmailPushNotification{
		EmailAddress: strings.ToLower(strings.TrimSpace(inner.EmailAddress)),
		HistoryID:    int64(inner.HistoryID),
		MessageID:    env.Message.MessageID,
		Subscription: env.Subscription,
	}, nil
}

func decodeFlexibleBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("invalid base64 data")
}

// BuildGmailSyncJob translates a verified Gmail Pub/Sub Push notification into a P100 realtime incremental job.
func BuildGmailSyncJob(orgID, accountID, folderID string, notif *GmailPushNotification, now time.Time) storage.MailSyncJob {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	payloadRaw, _ := json.Marshal(map[string]any{
		"source":        "gmail_pubsub",
		"email_address": notif.EmailAddress,
		"history_id":    notif.HistoryID,
		"message_id":    notif.MessageID,
		"subscription":  notif.Subscription,
	})
	dedupeTarget := strings.TrimSpace(accountID)
	if dedupeTarget == "" {
		dedupeTarget = notif.EmailAddress
	}
	dedupe := fmt.Sprintf("gmail:%s:%d", dedupeTarget, notif.HistoryID)
	return storage.MailSyncJob{
		OrgID:          orgID,
		AccountID:      accountID,
		FolderID:       folderID,
		ProviderBucket: "gmail_api",
		JobType:        "incremental",
		Priority:       storage.PriorityRealtime,
		Payload:        payloadRaw,
		DedupeKey:      dedupe,
		RunAfter:       now.UTC(),
	}
}
