package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	defaultGmailOAuthTokenURL    = "https://oauth2.googleapis.com/token"
	defaultM365OAuthTokenURLTmpl = "https://login.microsoftonline.com/%s/oauth2/v2.0/token"
	emailOAuthTokenRefreshMargin = 60 * time.Second
)

// ErrXOAUTH2AuthFailed is returned when RFC 7628 / XOAUTH2 SASL authentication or token refresh fails.
var ErrXOAUTH2AuthFailed = errors.New("channel-email: XOAUTH2 authentication failed")

// EncodeXOAUTH2InitialResponse builds base64("user=<email>\x01auth=Bearer <token>\x01\x01").
func EncodeXOAUTH2InitialResponse(email, accessToken string) string {
	raw := fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", strings.TrimSpace(email), strings.TrimSpace(accessToken))
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

// DecodeXOAUTH2InitialResponse decodes and validates a Base64-encoded SASL XOAUTH2 initial response.
func DecodeXOAUTH2InitialResponse(encoded string) (email, accessToken string, err error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", "", fmt.Errorf("%w: invalid base64 payload: %v", ErrXOAUTH2AuthFailed, err)
	}
	s := string(raw)
	if !strings.HasSuffix(s, "\x01\x01") {
		return "", "", fmt.Errorf("%w: missing trailing SOH SOH terminator", ErrXOAUTH2AuthFailed)
	}
	trimmed := strings.TrimSuffix(s, "\x01\x01")
	for _, p := range strings.Split(trimmed, "\x01") {
		if strings.HasPrefix(p, "user=") {
			email = strings.TrimPrefix(p, "user=")
		} else if strings.HasPrefix(p, "auth=Bearer ") {
			accessToken = strings.TrimPrefix(p, "auth=Bearer ")
		}
	}
	if email == "" || accessToken == "" {
		return "", "", fmt.Errorf("%w: missing user or Bearer token in XOAUTH2 payload", ErrXOAUTH2AuthFailed)
	}
	return email, accessToken, nil
}

type xoauth2SMTPAuth struct {
	email          string
	accessToken    string
	allowUnsecured bool
}

// NewXOAUTH2SMTPAuth returns a standard library net/smtp.Auth implementing SASL AUTH XOAUTH2.
func NewXOAUTH2SMTPAuth(email, accessToken string, allowInsecure bool) smtp.Auth {
	return &xoauth2SMTPAuth{
		email:          strings.TrimSpace(email),
		accessToken:    strings.TrimSpace(accessToken),
		allowUnsecured: allowInsecure,
	}
}

func (a *xoauth2SMTPAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if server == nil {
		return "", nil, fmt.Errorf("%w: nil SMTP server info", ErrXOAUTH2AuthFailed)
	}
	if !server.TLS && !a.allowUnsecured {
		return "", nil, fmt.Errorf("%w: refusing XOAUTH2 over unencrypted SMTP connection", ErrXOAUTH2AuthFailed)
	}
	if a.email == "" || a.accessToken == "" {
		return "", nil, fmt.Errorf("%w: email and access_token are required", ErrXOAUTH2AuthFailed)
	}
	initial := []byte(fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", a.email, a.accessToken))
	return "XOAUTH2", initial, nil
}

func (a *xoauth2SMTPAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		return nil, fmt.Errorf("%w: server challenge/error: %s", ErrXOAUTH2AuthFailed, strings.TrimSpace(string(fromServer)))
	}
	return nil, nil
}

// OAuth2TokenSource exchanges and caches OAuth2 Bearer access tokens using refresh_token grants.
type OAuth2TokenSource struct {
	providerPreset    string
	tenantID          string
	tokenURL          string
	clientID          string
	clientSecret      string
	refreshToken      string
	staticAccessToken string
	scopes            []string
	egressDomains     []string
	allowCustomBase   bool
	httpClient        *http.Client
	nowFn             func() time.Time

	mu        sync.Mutex
	cached    string
	expiresAt time.Time
	sf        singleflight.Group
}

// RefreshToken returns the current (possibly provider-rotated) OAuth2 refresh token.
func (s *OAuth2TokenSource) RefreshToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refreshToken
}

func newOAuth2TokenSource(cfg Config, egressDomains []string, hc *http.Client) (*OAuth2TokenSource, error) {
	tokenURL := strings.TrimSpace(cfg.OAuthEndpointURL)
	if tokenURL == "" {
		switch strings.ToLower(strings.TrimSpace(cfg.ProviderPreset)) {
		case "microsoft365", "m365", "outlook":
			tenant := strings.TrimSpace(cfg.OAuthTenantID)
			if tenant == "" {
				tenant = "common"
			}
			tokenURL = fmt.Sprintf(defaultM365OAuthTokenURLTmpl, url.PathEscape(tenant))
		default:
			tokenURL = defaultGmailOAuthTokenURL
		}
	}
	hasRefresh := strings.TrimSpace(cfg.OAuthClientID) != "" && strings.TrimSpace(cfg.OAuthRefreshToken) != ""
	hasStatic := strings.TrimSpace(cfg.OAuthAccessToken) != ""
	if !hasRefresh && !hasStatic {
		return nil, fmt.Errorf("%w: requires (oauth_client_id + oauth_refresh_token) or oauth_access_token", ErrXOAUTH2AuthFailed)
	}
	validURL, err := validateTokenURL(tokenURL, cfg.AllowCustomBase, egressDomains)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrXOAUTH2AuthFailed, err)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	ts := &OAuth2TokenSource{
		providerPreset:    cfg.ProviderPreset,
		tenantID:          cfg.OAuthTenantID,
		tokenURL:          validURL,
		clientID:          strings.TrimSpace(cfg.OAuthClientID),
		clientSecret:      strings.TrimSpace(cfg.OAuthClientSecret),
		refreshToken:      strings.TrimSpace(cfg.OAuthRefreshToken),
		staticAccessToken: strings.TrimSpace(cfg.OAuthAccessToken),
		egressDomains:     egressDomains,
		allowCustomBase:   cfg.AllowCustomBase,
		httpClient:        hc,
		nowFn:             nowFn,
	}
	if hasStatic && !hasRefresh {
		ts.cached = ts.staticAccessToken
		ts.expiresAt = nowFn().Add(365 * 24 * time.Hour)
	}
	return ts, nil
}

// Token returns a valid OAuth2 access token, refreshing via refresh_token when expired.
// Concurrent callers coalesce via singleflight and provider-rotated refresh_token values are preserved.
func (s *OAuth2TokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	now := s.nowFn()
	if s.cached != "" && now.Add(emailOAuthTokenRefreshMargin).Before(s.expiresAt) {
		tok := s.cached
		s.mu.Unlock()
		return tok, nil
	}
	if s.refreshToken == "" {
		if s.cached != "" {
			tok := s.cached
			s.mu.Unlock()
			return tok, nil
		}
		s.mu.Unlock()
		return "", fmt.Errorf("%w: refresh_token is empty", ErrXOAUTH2AuthFailed)
	}
	s.mu.Unlock()

	val, err, _ := s.sf.Do("refresh", func() (any, error) {
		s.mu.Lock()
		now := s.nowFn()
		if s.cached != "" && now.Add(emailOAuthTokenRefreshMargin).Before(s.expiresAt) {
			tok := s.cached
			s.mu.Unlock()
			return tok, nil
		}
		curRefresh := s.refreshToken
		curCached := s.cached
		s.mu.Unlock()

		form := url.Values{}
		form.Set("grant_type", "refresh_token")
		form.Set("client_id", s.clientID)
		if s.clientSecret != "" {
			form.Set("client_secret", s.clientSecret)
		}
		form.Set("refresh_token", curRefresh)
		if len(s.scopes) > 0 {
			form.Set("scope", strings.Join(s.scopes, " "))
		}

		secrets := []string{s.clientSecret, curRefresh, s.staticAccessToken, curCached}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return "", errors.New(scrubSecrets(err.Error(), secrets...))
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := s.httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("%w: refresh token request: %s", ErrXOAUTH2AuthFailed, scrubSecrets(err.Error(), secrets...))
		}
		defer resp.Body.Close()

		raw, err := readBoundedBody(resp.Body, maxTokenRespBytes)
		if err != nil {
			return "", fmt.Errorf("%w: read token response: %s", ErrXOAUTH2AuthFailed, scrubSecrets(err.Error(), secrets...))
		}
		var out struct {
			AccessToken      string `json:"access_token"`
			RefreshToken     string `json:"refresh_token"`
			ExpiresIn        int64  `json:"expires_in"`
			TokenType        string `json:"token_type"`
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", fmt.Errorf("%w: decode token response: %s", ErrXOAUTH2AuthFailed, scrubSecrets(err.Error(), secrets...))
		}
		if out.RefreshToken != "" {
			secrets = append(secrets, out.RefreshToken)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || strings.TrimSpace(out.AccessToken) == "" {
			return "", fmt.Errorf("%w: token endpoint HTTP %d (error=%s)", ErrXOAUTH2AuthFailed, resp.StatusCode, scrubSecrets(out.Error, secrets...))
		}

		ttl := time.Duration(out.ExpiresIn) * time.Second
		if ttl <= 0 {
			ttl = 3600 * time.Second
		}
		s.mu.Lock()
		s.cached = out.AccessToken
		s.expiresAt = now.Add(ttl)
		if rotated := strings.TrimSpace(out.RefreshToken); rotated != "" {
			s.refreshToken = rotated
		}
		tok := s.cached
		s.mu.Unlock()
		return tok, nil
	})
	if err != nil {
		return "", err
	}
	return val.(string), nil
}

// Invalidate clears the cached access token.
func (s *OAuth2TokenSource) Invalidate() {
	s.mu.Lock()
	s.cached = ""
	s.expiresAt = time.Time{}
	s.mu.Unlock()
}

type outboundMailEnvelope struct {
	From        string
	To          []string
	Cc          []string
	Subject     string
	MessageID   string
	InReplyTo   string
	References  []string
	OutboundID  string
	PlainBody   string
	HTMLBody    string
	Attachments []fetchedAttachment
	Now         time.Time
}

// SendMail connects via TLS SMTP (STARTTLS or implicit TLS on 465), authenticates via XOAUTH2 or PLAIN,
// and delivers an RFC 5322 multipart/alternative email with optional In-Reply-To / References headers.
func (p *Plugin) SendMail(ctx context.Context, to, subject, plainBody, htmlBody, inReplyTo string) (string, error) {
	to, err := sanitizeHeaderValue(firstNonEmpty(to, p.cfg.DefaultRecipient))
	if err != nil {
		return "", fmt.Errorf("channel-email: invalid recipient: %w", err)
	}
	if to == "" {
		return "", errors.New("channel-email: recipient email is required")
	}
	from, err := sanitizeHeaderValue(firstNonEmpty(p.cfg.FromAddress, p.cfg.Username))
	if err != nil {
		return "", fmt.Errorf("channel-email: invalid from_address: %w", err)
	}
	subject, err = sanitizeHeaderValue(subject)
	if err != nil {
		return "", fmt.Errorf("channel-email: invalid subject: %w", err)
	}
	inReplyTo, err = sanitizeHeaderValue(inReplyTo)
	if err != nil {
		return "", fmt.Errorf("channel-email: invalid reply_to: %w", err)
	}

	msgID := generateEmailMessageID(from)
	var refs []string
	if inReplyTo != "" {
		ref := inReplyTo
		if !strings.HasPrefix(ref, "<") {
			ref = "<" + ref + ">"
		}
		inReplyTo = ref
		refs = []string{ref}
	}
	env := outboundMailEnvelope{
		From:       from,
		To:         []string{to},
		Subject:    subject,
		MessageID:  msgID,
		InReplyTo:  inReplyTo,
		References: refs,
		PlainBody:  plainBody,
		HTMLBody:   htmlBody,
		Now:        p.nowFn().UTC(),
	}
	if err := p.sendMailEnvelope(ctx, env); err != nil {
		return "", err
	}
	return msgID, nil
}

func (p *Plugin) sendMailEnvelope(ctx context.Context, env outboundMailEnvelope) error {
	client, err := p.dialAndAuthenticateSMTP(ctx)
	if err != nil {
		return err
	}
	defer client.Close()

	if err := client.Mail(env.From); err != nil {
		return fmt.Errorf("smtp MAIL FROM failed: %w", err)
	}
	for _, rcpt := range env.To {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("smtp RCPT TO failed: %w", err)
		}
	}
	for _, rcpt := range env.Cc {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("smtp RCPT TO (cc) failed: %w", err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA failed: %w", err)
	}
	if err := writeMultipartEnvelopeMessage(w, env); err != nil {
		_ = w.Close()
		return fmt.Errorf("smtp write message failed: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp finalize DATA failed: %w", err)
	}
	_ = client.Quit()
	return nil
}

func (p *Plugin) dialAndAuthenticateSMTP(ctx context.Context) (*smtp.Client, error) {
	if err := validateMailHost(p.cfg.SMTPHost, p.cfg.AllowCustomBase); err != nil {
		return nil, fmt.Errorf("channel-email: unsafe smtp_host: %w", err)
	}
	addr := net.JoinHostPort(p.cfg.SMTPHost, strconv.Itoa(p.cfg.SMTPPort))

	dialFn := p.cfg.DialContext
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: 15 * time.Second}
		dialFn = safeDialContext(dialer, p.cfg.AllowCustomBase)
	}

	tlsCfg := p.effectiveTLSConfig(p.cfg.SMTPHost)
	useImplicitTLS := p.cfg.ImplicitSMTPTLS || p.cfg.SMTPPort == 465

	var conn net.Conn
	if useImplicitTLS {
		rawConn, dialErr := dialFn(ctx, "tcp", addr)
		if dialErr != nil {
			return nil, fmt.Errorf("smtp dial %s: %w", addr, dialErr)
		}
		tlsConn := tls.Client(rawConn, tlsCfg)
		if hsErr := tlsConn.HandshakeContext(ctx); hsErr != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("smtp implicit TLS handshake: %w", hsErr)
		}
		conn = tlsConn
	} else {
		var dialErr error
		conn, dialErr = dialFn(ctx, "tcp", addr)
		if dialErr != nil {
			return nil, fmt.Errorf("smtp dial %s: %w", addr, dialErr)
		}
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	client, err := smtp.NewClient(conn, p.cfg.SMTPHost)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("smtp new client: %w", err)
	}
	if err := client.Hello("fdbase.local"); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("smtp EHLO failed: %w", err)
	}

	if !useImplicitTLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				_ = client.Close()
				return nil, fmt.Errorf("smtp STARTTLS failed: %w", err)
			}
		} else if !p.cfg.AllowInsecureAuth {
			_ = client.Close()
			return nil, fmt.Errorf("%w: SMTP server %s does not advertise STARTTLS", ErrXOAUTH2AuthFailed, addr)
		}
	}

	var auth smtp.Auth
	if p.isXOAUTH2() {
		if p.tokenSource == nil {
			_ = client.Close()
			return nil, fmt.Errorf("%w: token source not configured", ErrXOAUTH2AuthFailed)
		}
		tok, tokErr := p.tokenSource.Token(ctx)
		if tokErr != nil {
			_ = client.Close()
			return nil, tokErr
		}
		auth = NewXOAUTH2SMTPAuth(p.cfg.Username, tok, p.cfg.AllowInsecureAuth)
	} else {
		auth = smtp.PlainAuth("", p.cfg.Username, p.cfg.Password, p.cfg.SMTPHost)
	}

	if err := client.Auth(auth); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("%w: %s", ErrXOAUTH2AuthFailed, scrubSecrets(err.Error(), p.secrets()...))
	}
	return client, nil
}

func (p *Plugin) effectiveTLSConfig(serverName string) *tls.Config {
	if p.cfg.TLSConfig != nil {
		cloned := p.cfg.TLSConfig.Clone()
		if cloned.ServerName == "" {
			cloned.ServerName = serverName
		}
		return cloned
	}
	return &tls.Config{
		ServerName: serverName,
		MinVersion: tls.VersionTLS12,
	}
}

func generateEmailMessageID(from string) string {
	var rnd [12]byte
	_, _ = rand.Read(rnd[:])
	domain := "fdbase.local"
	if _, after, ok := strings.Cut(from, "@"); ok && strings.TrimSpace(after) != "" {
		domain = strings.TrimSpace(after)
	}
	return fmt.Sprintf("<%s.%d@%s>", hex.EncodeToString(rnd[:]), time.Now().UTC().UnixNano(), domain)
}

func buildMultipartEmailMessage(from, to, subject, messageID, inReplyTo, plainBody, htmlBody string, now time.Time) []byte {
	var refs []string
	if inReplyTo != "" {
		ref := inReplyTo
		if !strings.HasPrefix(ref, "<") {
			ref = "<" + ref + ">"
		}
		inReplyTo = ref
		refs = []string{ref}
	}
	return buildMultipartEnvelopeMessage(outboundMailEnvelope{
		From:       from,
		To:         []string{to},
		Subject:    subject,
		MessageID:  messageID,
		InReplyTo:  inReplyTo,
		References: refs,
		PlainBody:  plainBody,
		HTMLBody:   htmlBody,
		Now:        now,
	})
}

func buildMultipartEnvelopeMessage(env outboundMailEnvelope) []byte {
	var b bytes.Buffer
	_ = writeMultipartEnvelopeMessage(&b, env)
	return b.Bytes()
}

func writeMultipartEnvelopeMessage(w io.Writer, env outboundMailEnvelope) error {
	var altRnd [8]byte
	_, _ = rand.Read(altRnd[:])
	altBoundary := "fdbase-alt-" + hex.EncodeToString(altRnd[:])

	writef := func(format string, args ...any) error {
		_, err := fmt.Fprintf(w, format, args...)
		return err
	}

	if err := writef("From: %s\r\n", env.From); err != nil {
		return err
	}
	if err := writef("To: %s\r\n", strings.Join(env.To, ", ")); err != nil {
		return err
	}
	if len(env.Cc) > 0 {
		if err := writef("Cc: %s\r\n", strings.Join(env.Cc, ", ")); err != nil {
			return err
		}
	}
	if err := writef("Subject: %s\r\n", mime.QEncoding.Encode("utf-8", env.Subject)); err != nil {
		return err
	}
	if err := writef("Date: %s\r\n", env.Now.UTC().Format(time.RFC1123Z)); err != nil {
		return err
	}
	if err := writef("Message-ID: %s\r\n", env.MessageID); err != nil {
		return err
	}
	if env.InReplyTo != "" {
		ref := env.InReplyTo
		if !strings.HasPrefix(ref, "<") {
			ref = "<" + ref + ">"
		}
		if err := writef("In-Reply-To: %s\r\n", ref); err != nil {
			return err
		}
	}
	if len(env.References) > 0 {
		if err := writef("References: %s\r\n", strings.Join(env.References, " ")); err != nil {
			return err
		}
	}
	if env.OutboundID != "" {
		if err := writef("%s: %s\r\n", HeaderOutboundID, env.OutboundID); err != nil {
			return err
		}
	}
	if err := writef("MIME-Version: 1.0\r\n"); err != nil {
		return err
	}

	if len(env.Attachments) == 0 {
		return writeAlternativeOrPlainPart(w, altBoundary, env.PlainBody, env.HTMLBody)
	}

	var mixRnd [8]byte
	_, _ = rand.Read(mixRnd[:])
	mixBoundary := "fdbase-mix-" + hex.EncodeToString(mixRnd[:])
	if err := writef("Content-Type: multipart/mixed; boundary=%q\r\n\r\n", mixBoundary); err != nil {
		return err
	}
	if err := writef("--%s\r\n", mixBoundary); err != nil {
		return err
	}
	if err := writeAlternativeOrPlainPart(w, altBoundary, env.PlainBody, env.HTMLBody); err != nil {
		return err
	}

	for _, att := range env.Attachments {
		if err := writef("--%s\r\n", mixBoundary); err != nil {
			return err
		}
		ct := mime.FormatMediaType(att.MimeType, map[string]string{"name": att.Filename})
		if ct == "" {
			ct = "application/octet-stream"
		}
		cd := mime.FormatMediaType("attachment", map[string]string{"filename": att.Filename})
		if cd == "" {
			cd = "attachment"
		}
		if err := writef("Content-Type: %s\r\nContent-Disposition: %s\r\nContent-Transfer-Encoding: base64\r\n\r\n", ct, cd); err != nil {
			return err
		}
		if err := streamBase64Wrapped(w, att.Data); err != nil {
			return err
		}
	}
	return writef("--%s--\r\n", mixBoundary)
}

func writeAlternativeOrPlainPart(w io.Writer, boundary, plainBody, htmlBody string) error {
	if strings.TrimSpace(htmlBody) == "" {
		_, err := fmt.Fprintf(w, "Content-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n", plainBody)
		return err
	}
	_, err := fmt.Fprintf(w,
		"Content-Type: multipart/alternative; boundary=%q\r\n\r\n--%s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n--%s\r\nContent-Type: text/html; charset=utf-8\r\n\r\n%s\r\n--%s--\r\n",
		boundary, boundary, plainBody, boundary, htmlBody, boundary,
	)
	return err
}
