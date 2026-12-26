package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/ext-mail-archive/cas"
	"github.com/fdbase/plugins/ext-mail-archive/driver"
	"github.com/fdbase/plugins/ext-mail-archive/migrations"
	mailmime "github.com/fdbase/plugins/ext-mail-archive/mime"
	"github.com/fdbase/plugins/ext-mail-archive/pipeline"
	"github.com/fdbase/plugins/ext-mail-archive/security"
	"github.com/fdbase/plugins/ext-mail-archive/storage"
	"github.com/fdbase/plugins/ext-mail-archive/ui"
	"github.com/fdbase/plugins/internal/appstorekit"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

const (
	defaultMailArchiveSlug    = "ext-mail-archive"
	internalTransparentHeader = "X-ExtMailArchive-Wire-Body"
	routeAPIPrefix            = "/api/v1/ext/routes/ext-mail-archive"
	staticAppPrefix           = ui.MountPrefix
	pgOpTimeout               = 15 * time.Second

	ToolMailSearch               = "mail.search"
	ToolMailGetThread            = "mail.get_thread"
	ToolMailGetMessage           = "mail.get_message"
	ToolMailListCommitments      = "mail.list_commitments"
	ToolMailListAttachments      = "mail.list_attachments"
	ToolMailDraftReply           = "mail.draft_reply"
	ToolMailExportHandoverBundle = "mail.export_handover_bundle"
	ToolMailSyncNow              = "mail.sync_now"
	ToolMailApplyLegalHold       = "mail.apply_legal_hold"

	maxProxyImageBytes = 4 << 20 // 4 MiB hard cap for cookie-free external image proxy
)

// Config configures the ext-mail-archive Wire v2 sidecar plugin.
type Config struct {
	Slug              string
	Version           string
	Transport         string // "unix_socket" | "reverse_ws" | "streamable_http"
	Endpoint          string
	SocketPath        string
	Token             string
	DatabaseURL       string
	CASBaseURL        string // Optional L2-CAS-01 host base URL; falls back to LocalCASStore when empty
	LocalCASDir       string
	WORMPolicy        string // "adaptive_dkim" (default) | "full_worm" | "cas_stripped"
	InternalDomains   []string
	DomainAliases     map[string]string
	HeartbeatInterval time.Duration
	Now               func() time.Time
	Store             storage.Store
	CAS               cas.Store
	AuditSink              security.AuditSink
	ProxyHTTPClient        *http.Client // Optional override for deterministic SSRF/proxy testing
	Dialer                 func(ctx context.Context) (wireclient.Transport, error)
	M365WebhookClientState string
	GmailWebhookToken      string
	M365DriverOpts         *driver.M365GraphOptions
	GmailDriverOpts        *driver.GmailAPIOptions
	IMAPDialerOpts         driver.DialerOptions
	OfflineImportRoot      string
}

// MemoryAuditSink records immutable cross-person access audits in memory (for tests / standalone mode).
type MemoryAuditSink struct {
	mu      sync.Mutex
	FailErr error
	Records []security.AuditRecord
}

func (m *MemoryAuditSink) RecordAccess(_ context.Context, rec security.AuditRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailErr != nil {
		return m.FailErr
	}
	m.Records = append(m.Records, rec)
	return nil
}

func (m *MemoryAuditSink) Snapshot() []security.AuditRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]security.AuditRecord, len(m.Records))
	copy(cp, m.Records)
	return cp
}

type mailCommitmentRecord struct {
	ID           string `json:"id"`
	OrgID        string `json:"org_id"`
	ThreadID     string `json:"thread_id"`
	MessageID    string `json:"message_id"`
	CustomerID   string `json:"customer_id,omitempty"`
	Direction    string `json:"direction"`
	ActorEmail   string `json:"actor_email,omitempty"`
	Description  string `json:"description"`
	DueDate      string `json:"due_date,omitempty"`
	Severity     string `json:"severity"`
	Status       string `json:"status"`
	SourceAnchor string `json:"source_anchor"`
	Excerpt      string `json:"excerpt,omitempty"`
}

type replyDraftRecord struct {
	ID                   string     `json:"id"`
	OrgID                string     `json:"org_id"`
	ThreadID             string     `json:"thread_id"`
	ReplyToMessageID     string     `json:"reply_to_message_id"`
	FromMailboxID        string     `json:"from_mailbox_id,omitempty"`
	Subject              string     `json:"subject"`
	To                   []string   `json:"to"`
	Cc                   []string   `json:"cc"`
	VerifiedParticipants []string   `json:"verified_participants"`
	QuotedPrice          string     `json:"quoted_price,omitempty"`
	BodyMarkdown         string     `json:"body_markdown"`
	BodyHTML             string     `json:"body_html,omitempty"`
	AttachmentURIs       []string   `json:"attachment_uris,omitempty"`
	EvidenceLabel        string     `json:"evidence_label,omitempty"`
	Status               string     `json:"status"` // pending|approved_pending_dispatch|rejected
	ApprovedPayloadHash  string     `json:"approved_payload_hash,omitempty"`
	DecidedBy            string     `json:"decided_by,omitempty"`
	DecidedAt            *time.Time `json:"decided_at,omitempty"`
	CreatedBy            string     `json:"created_by"`
	CreatedAt            time.Time  `json:"created_at"`
}

// CanonicalOutboundPayload mirrors channel-email.CanonicalOutboundPayload byte-for-byte
// so approved_payload_hash generated upon HITL confirmation verifies identically in channel-email.
type CanonicalOutboundPayload struct {
	FromMailboxID  string   `json:"from_mailbox_id"`
	ToEmails       []string `json:"to_emails"`
	CcEmails       []string `json:"cc_emails"`
	Subject        string   `json:"subject"`
	BodyMarkdown   string   `json:"body_markdown"`
	BodyHTML       string   `json:"body_html"`
	AttachmentURIs []string `json:"attachment_uris"`
}

// ComputeApprovedPayloadHash computes the exact canonical lowercase hex SHA-256 hash
// expected by channel-email/send_reply.go (ComputeApprovedPayloadHash).
func ComputeApprovedPayloadHash(p CanonicalOutboundPayload) string {
	fromNorm := strings.ToLower(strings.TrimSpace(p.FromMailboxID))
	if parsed, err := mail.ParseAddress(fromNorm); err == nil {
		fromNorm = strings.ToLower(strings.TrimSpace(parsed.Address))
	}
	norm := CanonicalOutboundPayload{
		FromMailboxID:  fromNorm,
		ToEmails:       normalizeSortedEmails(p.ToEmails),
		CcEmails:       normalizeSortedEmails(p.CcEmails),
		Subject:        strings.TrimSpace(p.Subject),
		BodyMarkdown:   normalizeLineEndings(p.BodyMarkdown),
		BodyHTML:       normalizeLineEndings(p.BodyHTML),
		AttachmentURIs: normalizeSortedStrings(p.AttachmentURIs),
	}
	raw, _ := json.Marshal(norm)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func normalizeSortedEmails(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.ToLower(strings.TrimSpace(raw))
		if parsed, err := mail.ParseAddress(s); err == nil {
			s = strings.ToLower(strings.TrimSpace(parsed.Address))
		}
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func normalizeSortedStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

func normalizeLineEndings(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(s)
}

type cidAttachmentMeta struct {
	OrgID        string
	MessageID    string
	BlobSHA256   string
	DeclaredMIME string
}

// Plugin wires ext-mail-archive storage, CAS, streaming MIME, wash-on-ingest pipeline,
// zero-trust security, embedded Tone UI, Wire v2 tools, and Ontology wire_provider.
type Plugin struct {
	cfg        Config
	manifestV1 *extsdk.Manifest
	manifestV2 *extsdk.ManifestV2
	client     *wireclient.Client
	store      storage.Store
	pgPool     *pgxpool.Pool
	pgStore    *storage.PGStore
	casStore   cas.Store
	localCAS   *cas.LocalCASStore
	parser     *mailmime.StreamingParser
	domainDir  *pipeline.DomainDirectory
	sigCache   *pipeline.SignatureClusterCache
	threadRes  *pipeline.ThreadResolver
	exclusions *security.ExclusionEngine
	auditor    security.AuditSink
	proxyHTTP  *http.Client
	now        func() time.Time

	mu             sync.RWMutex
	storageMode    string
	rawHTMLByMsg   map[string]string
	messageIDs     map[string][]string // orgID -> []messageID (recency index for timeline/ontology)
	threadIDs      map[string][]string // orgID -> []threadID
	entityLinks    map[string][]pipeline.EntityLink
	entityCatalog  *pipeline.EntityCatalog
	grants         map[string][]security.DelegatedGrant // orgID -> grants
	legalHolds     map[string][]security.LegalHold      // orgID -> holds
	commitments    map[string][]mailCommitmentRecord    // orgID -> commitments
	drafts         map[string][]*replyDraftRecord       // orgID -> drafts
	userEmailToID  map[string]string                    // lower(email) -> userID
	userIDToEmail  map[string]string                    // userID -> lower(email)
	cidAttachments map[string]cidAttachmentMeta         // attachmentID -> CAS/ACL lookup
	deletedMsgs    map[string]bool                      // orgID|messageID -> tombstoned
	auditRecords   []security.AuditRecord
	closeOnce      sync.Once
}

func loadEmbeddedManifest() (*extsdk.Manifest, *extsdk.ManifestV2, error) {
	m2, err := extsdk.ParseManifestV2(embeddedManifest)
	if err != nil {
		return nil, nil, fmt.Errorf("parse embedded ext-mail-archive manifest v2: %w", err)
	}
	return m2.ToManifestV1(), m2, nil
}

// NewPlugin initializes ext-mail-archive with PG17 isolated schema migrations (or MemStore fallback),
// L2-CAS-01 client (or os.Root LocalCASStore fallback), and full Wire v2 handlers.
func NewPlugin(cfg Config) (*Plugin, error) {
	m1, m2, err := loadEmbeddedManifest()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Slug) == "" {
		cfg.Slug = m2.Slug
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = m2.Version
	}
	if strings.TrimSpace(cfg.Transport) == "" {
		cfg.Transport = string(extsdk.TransportUnixSocket)
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if strings.TrimSpace(cfg.WORMPolicy) == "" {
		cfg.WORMPolicy = "adaptive_dkim"
	}

	var (
		pgPool      *pgxpool.Pool
		pgStore     *storage.PGStore
		storageMode = "memory"
	)
	store := cfg.Store
	if strings.TrimSpace(cfg.DatabaseURL) != "" {
		initCtx, cancel := context.WithTimeout(context.Background(), pgOpTimeout)
		pool, pErr := appstorekit.OpenPool(initCtx, cfg.DatabaseURL, migrations.SchemaName)
		if pErr != nil {
			cancel()
			return nil, fmt.Errorf("connect %s pg17 pool: %w", migrations.SchemaName, pErr)
		}
		ps, sErr := storage.NewPGStore(pool)
		if sErr != nil {
			pool.Close()
			cancel()
			return nil, sErr
		}
		if mErr := ps.RunMigrations(initCtx); mErr != nil {
			pool.Close()
			cancel()
			return nil, fmt.Errorf("run %s migrations: %w", migrations.SchemaName, mErr)
		}
		cancel()
		pgPool = pool
		pgStore = ps
		storageMode = "pg17+mem_index"
	}
	if store == nil {
		store = storage.NewMemStore()
	}

	casStore := cfg.CAS
	var localCAS *cas.LocalCASStore
	if casStore == nil {
		if strings.TrimSpace(cfg.CASBaseURL) != "" && strings.TrimSpace(cfg.Token) != "" {
			hc, cErr := cas.NewHTTPClient(cas.HTTPClientConfig{
				BaseURL:     cfg.CASBaseURL,
				PluginToken: cfg.Token,
			})
			if cErr != nil {
				if pgPool != nil {
					pgPool.Close()
				}
				return nil, fmt.Errorf("init L2-CAS-01 client: %w", cErr)
			}
			casStore = hc
		} else {
			casDir := strings.TrimSpace(cfg.LocalCASDir)
			if casDir == "" {
				tmpDir, tErr := os.MkdirTemp("", "fdbase-mail-cas-*")
				if tErr != nil {
					if pgPool != nil {
						pgPool.Close()
					}
					return nil, fmt.Errorf("create local cas dir: %w", tErr)
				}
				casDir = tmpDir
			}
			lc, lErr := cas.NewLocalCASStore(casDir, 0)
			if lErr != nil {
				if pgPool != nil {
					pgPool.Close()
				}
				return nil, fmt.Errorf("init local cas store: %w", lErr)
			}
			localCAS = lc
			casStore = lc
		}
	}

	excl, err := security.NewExclusionEngine(security.DefaultSensitivePresets("vault-sensitive"))
	if err != nil {
		if localCAS != nil {
			_ = localCAS.Close()
		}
		if pgPool != nil {
			pgPool.Close()
		}
		return nil, err
	}

	auditor := cfg.AuditSink
	if auditor == nil {
		auditor = &MemoryAuditSink{}
	}

	proxyClient := cfg.ProxyHTTPClient
	if proxyClient == nil {
		tr := &http.Transport{
			DialContext:           security.SafeDialContext(nil, nil),
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   8 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
		}
		proxyClient = &http.Client{
			Transport: tr,
			Timeout:   15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("redirects disabled on cookie-free image proxy")
			},
		}
	}

	mCopy := *m2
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
		cfg:            cfg,
		manifestV1:     m1,
		manifestV2:     &mCopy,
		store:          store,
		pgPool:         pgPool,
		pgStore:        pgStore,
		casStore:       casStore,
		localCAS:       localCAS,
		parser:         mailmime.NewStreamingParser(casStore, mailmime.ParserConfig{WORMPolicy: cfg.WORMPolicy}),
		domainDir:      pipeline.NewDomainDirectory(cfg.InternalDomains, cfg.DomainAliases),
		sigCache:       pipeline.NewSignatureClusterCache(),
		threadRes:      pipeline.NewThreadResolver(),
		exclusions:     excl,
		auditor:        auditor,
		proxyHTTP:      proxyClient,
		now:            cfg.Now,
		storageMode:    storageMode,
		rawHTMLByMsg:   make(map[string]string),
		messageIDs:     make(map[string][]string),
		threadIDs:      make(map[string][]string),
		entityLinks:    make(map[string][]pipeline.EntityLink),
		entityCatalog:  &pipeline.EntityCatalog{},
		grants:         make(map[string][]security.DelegatedGrant),
		legalHolds:     make(map[string][]security.LegalHold),
		commitments:    make(map[string][]mailCommitmentRecord),
		drafts:         make(map[string][]*replyDraftRecord),
		userEmailToID:  make(map[string]string),
		userIDToEmail:  make(map[string]string),
		cidAttachments: make(map[string]cidAttachmentMeta),
		deletedMsgs:    make(map[string]bool),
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
			"cap.wire.ontology_provider/v1",
			"space.lifecycle",
			"http.assets",
			wireclient.MethodToolList,
			wireclient.MethodToolInvoke,
			wireclient.MethodHTTPInvoke,
			wireclient.MethodOntologyQuery,
			wireclient.MethodOntologyGet,
			wireclient.MethodPluginHealth,
			wireclient.MethodRPCCancel,
		},
		Reconnect: cfg.Dialer == nil,
		Dialer:    p.wrapDialer(cfg),
	})

	p.client.HandleHealth(func(_ context.Context) extsdk.HealthStatus {
		p.mu.RLock()
		totalMsgs := 0
		for _, ids := range p.messageIDs {
			totalMsgs += len(ids)
		}
		p.mu.RUnlock()
		return extsdk.HealthStatus{
			Healthy:   true,
			State:     "ready",
			Message:   fmt.Sprintf("ext-mail-archive ready (messages=%d, schema=%s)", totalMsgs, migrations.SchemaName),
			CheckedAt: p.now().UTC(),
			Details: map[string]string{
				"slug":         p.cfg.Slug,
				"version":      p.cfg.Version,
				"schema":       migrations.SchemaName,
				"storage_mode": p.storageMode,
				"worm_policy":  p.cfg.WORMPolicy,
			},
		}
	}).HandleTools(MailArchiveToolSpecs(cfg.Slug), p.executeTool).
		HandleHTTP(p.handleWireHTTP).
		HandleOntologyQuery(p.handleOntologyQuery).
		HandleOntologyGet(p.handleOntologyGet)

	return p, nil
}

// Run starts the Wire v2 sidecar loop until ctx is canceled.
func (p *Plugin) Run(ctx context.Context) error {
	defer p.Close()
	err := p.client.Run(ctx)
	if err != nil && ctx != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close releases client, CAS, and PG pool resources cleanly.
func (p *Plugin) Close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		if p.client != nil {
			_ = p.client.Close()
		}
		if p.localCAS != nil {
			_ = p.localCAS.Close()
		}
		if p.pgPool != nil {
			p.pgPool.Close()
		}
	})
}

func (p *Plugin) StorageMode() string { return p.storageMode }
func (p *Plugin) Dispatch(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *wireclient.RPCError) {
	return p.client.Dispatch(ctx, method, params)
}

// RegisterUserEmail binds an internal L1 user UUID to their normalized corporate email address
// so incoming messages automatically grant single-copy multi-principal ACL rows.
func (p *Plugin) RegisterUserEmail(userID, email string) {
	u := strings.TrimSpace(userID)
	e := strings.ToLower(strings.TrimSpace(email))
	if u == "" || e == "" {
		return
	}
	p.mu.Lock()
	p.userEmailToID[e] = u
	p.userIDToEmail[u] = e
	p.mu.Unlock()
}

// SetEntityCatalog injects customer/contact/deal/order directory entries for deterministic P1-P4 binding.
func (p *Plugin) SetEntityCatalog(cat *pipeline.EntityCatalog) {
	p.mu.Lock()
	if cat == nil {
		p.entityCatalog = &pipeline.EntityCatalog{}
	} else {
		p.entityCatalog = cat
	}
	p.mu.Unlock()
}

// AddDelegatedGrant registers an L1-approved manager/handover/ediscovery delegated access grant.
func (p *Plugin) AddDelegatedGrant(g security.DelegatedGrant) {
	p.mu.Lock()
	p.grants[g.OrgID] = append(p.grants[g.OrgID], g)
	p.mu.Unlock()
}

// AddLegalHold activates a legal hold blocking deletion (409 MAIL_UNDER_LEGAL_HOLD).
func (p *Plugin) AddLegalHold(h security.LegalHold) {
	p.mu.Lock()
	p.legalHolds[h.OrgID] = append(p.legalHolds[h.OrgID], h)
	p.mu.Unlock()
}

// AddCommitment records an extracted commitment with verifiable fdb:// anchor.
func (p *Plugin) AddCommitment(c mailCommitmentRecord) {
	p.mu.Lock()
	p.commitments[c.OrgID] = append(p.commitments[c.OrgID], c)
	p.mu.Unlock()
}

// IngestRawEML runs the complete streaming MIME -> CAS -> Security -> Pipeline -> Storage flow.
type IngestEMLOptions struct {
	OrgID              string
	OriginSpaceID      string
	SharedSpaceID      string
	VisibilityScope    string // default "private_participants"; set "space_shared" for shared space mailbox
	AccountID          string
	FolderID           string
	SourceFolderRole   string // inbox|sent|journal
	RemoteMsgID        string
	RemoteUID          int64
	MailboxOwnerID     string
	InternalDate       time.Time
	EnvelopeSender     string
	EnvelopeRecipients []string
	IsJournalWrapper   bool
}

// NewDriverForAccount instantiates the matching MailSourceDriver for an enterprise mail account.
func (p *Plugin) NewDriverForAccount(acc storage.MailAccount) (driver.MailSourceDriver, error) {
	switch strings.ToLower(strings.TrimSpace(acc.DriverType)) {
	case "", "imap":
		return driver.NewIMAPDriver(p.cfg.IMAPDialerOpts, nil), nil
	case "m365_graph":
		var opts driver.M365GraphOptions
		if p.cfg.M365DriverOpts != nil {
			opts = *p.cfg.M365DriverOpts
		}
		if opts.Now == nil {
			opts.Now = p.now
		}
		return driver.NewM365GraphDriver(opts), nil
	case "gmail_api":
		var opts driver.GmailAPIOptions
		if p.cfg.GmailDriverOpts != nil {
			opts = *p.cfg.GmailDriverOpts
		}
		if opts.Now == nil {
			opts.Now = p.now
		}
		return driver.NewGmailAPIDriver(opts), nil
	case "smtp_journal":
		innerType := ""
		if acc.Config != nil {
			innerType, _ = acc.Config["journal_inner_driver"].(string)
		}
		var inner driver.MailSourceDriver
		if strings.EqualFold(strings.TrimSpace(innerType), "m365_graph") {
			var opts driver.M365GraphOptions
			if p.cfg.M365DriverOpts != nil {
				opts = *p.cfg.M365DriverOpts
			}
			inner = driver.NewM365GraphDriver(opts)
		} else {
			inner = driver.NewIMAPDriver(p.cfg.IMAPDialerOpts, nil)
		}
		return driver.NewJournalMailboxDriver(inner), nil
	case "offline_import":
		return driver.NewOfflineImportDriver(driver.OfflineOptions{
			AllowedImportRoot: p.cfg.OfflineImportRoot,
		}), nil
	default:
		return nil, fmt.Errorf("unsupported mail driver_type %q", acc.DriverType)
	}
}

// IngestFromDriverEnvelope streams a MailSourceDriver envelope (including SMTP Journal BCC recipients)
// directly into the full MIME -> CAS -> Security -> Pipeline -> Storage ingestion flow.
func (p *Plugin) IngestFromDriverEnvelope(
	ctx context.Context,
	orgID, originSpaceID, accountID, folderID, folderRole string,
	env driver.RawMessageEnvelope,
	rawStream io.Reader,
) (*storage.IngestResult, error) {
	role := strings.TrimSpace(folderRole)
	if env.IsJournalWrapper && (role == "" || role == "inbox") {
		role = "journal"
	}
	return p.IngestRawEML(ctx, rawStream, IngestEMLOptions{
		OrgID:              orgID,
		OriginSpaceID:      originSpaceID,
		AccountID:          accountID,
		FolderID:           folderID,
		SourceFolderRole:   role,
		RemoteMsgID:        env.RemoteMsgID,
		RemoteUID:          int64(env.RemoteUID),
		InternalDate:       env.InternalDate,
		EnvelopeSender:     env.EnvelopeSender,
		EnvelopeRecipients: env.EnvelopeRecipients,
		IsJournalWrapper:   env.IsJournalWrapper,
	})
}

func (p *Plugin) IngestRawEML(ctx context.Context, rawStream io.Reader, opts IngestEMLOptions) (*storage.IngestResult, error) {
	orgID := strings.TrimSpace(opts.OrgID)
	if orgID == "" {
		return nil, errors.New("org_id is required")
	}
	if opts.VisibilityScope == "" {
		opts.VisibilityScope = "private_participants"
	}
	if opts.SourceFolderRole == "" {
		if opts.IsJournalWrapper {
			opts.SourceFolderRole = "journal"
		} else {
			opts.SourceFolderRole = "inbox"
		}
	}

	// 0. Pre-CAS header exclusion precheck: guarantee true 0-byte CAS persistence when drop_before_ingest matches.
	replayStream, preExcl := precheckExclusionBeforeCAS(rawStream, p.exclusions)
	if preExcl.Action == security.ExclusionDropBeforeIngest {
		return &storage.IngestResult{Deduplicated: true}, nil
	}

	internalDate := opts.InternalDate
	if internalDate.IsZero() {
		internalDate = p.now().UTC()
	}
	parsed, err := p.parser.ParseStream(ctx, replayStream, mailmime.ParseOptions{
		OrgID:              orgID,
		OriginSpaceID:      opts.OriginSpaceID,
		SourceFolderRole:   opts.SourceFolderRole,
		InternalDate:       internalDate,
		EnvelopeSender:     opts.EnvelopeSender,
		EnvelopeRecipients: opts.EnvelopeRecipients,
	})
	if err != nil {
		return nil, err
	}

	// 1. Tenant RE2 sensitive exclusion guard (full decoded envelope defense-in-depth).
	allAddrs := make([]string, 0, 1+len(parsed.Message.ToAddresses)+len(parsed.Message.CcAddresses))
	allAddrs = append(allAddrs, parsed.Message.FromAddress)
	allAddrs = append(allAddrs, parsed.Message.ToAddresses...)
	allAddrs = append(allAddrs, parsed.Message.CcAddresses...)
	hdrsMulti := make(map[string][]string, len(parsed.Message.HeadersSafe))
	for k, v := range parsed.Message.HeadersSafe {
		hdrsMulti[k] = []string{v}
	}
	exclDec := p.exclusions.Evaluate(security.ExclusionEnvelope{
		Addresses: allAddrs,
		Subject:   parsed.Message.Subject,
		Headers:   hdrsMulti,
	})
	if exclDec.Action == security.ExclusionDropBeforeIngest {
		// Defense-in-depth: purge any blobs written during streaming parse that have no existing ref.
		for _, b := range parsed.BlobsTracked {
			if b.BlobSHA256 != "" {
				_ = p.casStore.Delete(ctx, orgID, b.BlobSHA256)
			}
		}
		return &storage.IngestResult{Deduplicated: true}, nil
	}

	// 2. Stage 0 deterministic zero-LLM triage.
	attNames := make([]string, 0, len(parsed.Attachments))
	for _, a := range parsed.Attachments {
		attNames = append(attNames, a.Filename)
	}
	triage := pipeline.TriageEmail(pipeline.TriageInput{
		FromAddress:     parsed.Message.FromAddress,
		Subject:         parsed.Message.Subject,
		Headers:         parsed.Message.HeadersSafe,
		AttachmentNames: attNames,
	})
	parsed.Message.TriageClass = string(triage.Class)

	// 3. Stage 1 deterministic delta body cleaning (strips quotes, signatures, <script>, hidden CSS).
	// Prefer W3C HTML5 DOM extraction when RawHTML is present so stripSimpleHTML fallback from MIME
	// parsing never bypasses <script>/<blockquote>/hidden-CSS stripping.
	plainInput := parsed.Message.CleanBodyText
	if strings.TrimSpace(parsed.RawHTML) != "" {
		plainInput = ""
	}
	cleanRes := pipeline.ExtractDeltaBody(parsed.Message.FromAddress, plainInput, parsed.RawHTML, p.sigCache)
	if strings.TrimSpace(cleanRes.CleanBodyText) == "" && strings.TrimSpace(parsed.Message.CleanBodyText) != "" {
		cleanRes = pipeline.ExtractDeltaBody(parsed.Message.FromAddress, parsed.Message.CleanBodyText, "", p.sigCache)
	}
	if strings.TrimSpace(cleanRes.CleanBodyText) != "" {
		parsed.Message.CleanBodyText = cleanRes.CleanBodyText
		parsed.Message.Snippet = truncateRunes(parsed.Message.CleanBodyText, 180)
	} else if parsed.Message.Snippet == "" {
		parsed.Message.Snippet = truncateRunes(parsed.Message.CleanBodyText, 180)
	}

	// 4. Full-surface Prompt Injection guard (Subject, FromName, Filenames, Plain/HTML Body).
	injRes := security.ScanPromptInjection(security.InjectionInput{
		Subject:             parsed.Message.Subject,
		FromName:            parsed.Message.FromName,
		FromAddress:         parsed.Message.FromAddress,
		PlainBody:           parsed.Message.CleanBodyText,
		HTMLBody:            parsed.RawHTML,
		AttachmentFilenames: attNames,
	})
	if injRes.Quarantined {
		parsed.Message.SecurityState = storage.SecurityQuarantined
		parsed.Message.TriageClass = string(pipeline.TriageSecurityQuarantine)
		parsed.Message.AIIndexable = false
	}

	// 5. Apply visibility scope / vault isolation.
	parsed.Message.VisibilityScope = opts.VisibilityScope
	parsed.Message.SharedSpaceID = opts.SharedSpaceID
	if exclDec.Action == security.ExclusionIsolateVaultSpace {
		parsed.Message.VisibilityScope = "vault_isolated"
		parsed.Message.SharedSpaceID = exclDec.TargetSpaceID
		parsed.Message.AIIndexable = false
	}

	// 6. Inspect attachment magic bytes/macros/compression-bombs BEFORE routing classification.
	for i := range parsed.Attachments {
		att := &parsed.Attachments[i]
		var attBytes []byte
		if att.BlobSHA256 != "" {
			if rc, _, gErr := p.casStore.Get(ctx, orgID, att.BlobSHA256, ""); gErr == nil {
				attBytes, _ = io.ReadAll(io.LimitReader(rc, security.DefaultAttachmentMaxBytes+1))
				_ = rc.Close()
			}
		}
		secRep := security.InspectAttachment(att.Filename, attBytes, security.AttachmentLimits{})
		att.HasMacro = secRep.HasMacro
		switch secRep.Status {
		case security.AttachmentBlockedExecutable:
			att.SecurityFlag = "blocked_executable"
			att.DocRoute = string(pipeline.RouteSecurityBlocked)
			continue
		case security.AttachmentArchiveBombSuspect:
			att.SecurityFlag = "archive_bomb_suspected"
			att.DocRoute = string(pipeline.RouteSecurityBlocked)
			continue
		case security.AttachmentMacroWarning:
			att.SecurityFlag = "macro_warning"
			att.DocRoute = string(pipeline.RouteSecurityBlocked)
			continue
		case security.AttachmentTooLarge:
			att.SecurityFlag = "blocked_executable"
			att.DocRoute = string(pipeline.RouteSecurityBlocked)
			continue
		}

		dec := pipeline.ClassifyAttachment(pipeline.AttachmentMeta{
			AttachmentID: att.ID,
			Filename:     att.Filename,
			MimeType:     att.MimeType,
			SizeBytes:    att.SizeBytes,
			SHA256:       att.BlobSHA256,
			IsInline:     att.IsInline,
			ContentID:    att.ContentID,
			HasMacro:     att.HasMacro,
		})
		att.DocRoute = string(dec.Route)
		if dec.Route == pipeline.RouteSecurityBlocked {
			att.SecurityFlag = "blocked_executable"
		}
	}

	// 7. Build single-copy multi-principal ACL rows from From/To/Cc/BCC/Owner/SpaceShared.
	acls := p.buildACLPrincipals(orgID, parsed, opts)

	// 8. Extract external corporate domains (excluding freemail & internal domains).
	extDomains := make([]string, 0, 2)
	seenDom := make(map[string]struct{})
	for _, addr := range allAddrs {
		if dom, ok := p.domainDir.CanonicalCorporateDomain(addr); ok {
			if _, dup := seenDom[dom]; !dup {
				seenDom[dom] = struct{}{}
				extDomains = append(extDomains, dom)
			}
		}
	}

	refID := opts.RemoteMsgID
	if refID == "" {
		refID = "ingest:" + newRandHex(8)
	}
	res, err := p.store.IngestMessage(ctx, storage.IngestInput{
		Message:           parsed.Message,
		ThreadRootHash:    parsed.ThreadRootHash,
		NormalizedSubject: parsed.NormalizedSubject,
		ExternalDomains:   extDomains,
		Ref: storage.MailMessageRef{
			OrgID:       orgID,
			AccountID:   firstNonEmpty(opts.AccountID, "acct-ingest"),
			FolderID:    firstNonEmpty(opts.FolderID, "fld-ingest"),
			RemoteUID:   opts.RemoteUID,
			RemoteMsgID: refID,
		},
		Attachments:      parsed.Attachments,
		ACLPrincipals:    acls,
		BCCSecrets:       parsed.ExtractedBCC,
		SourceFolderRole: opts.SourceFolderRole,
		HasCompleteDKIM:  parsed.HasCompleteDKIM,
		BlobsToTrack:     parsed.BlobsTracked,
	})
	if err != nil {
		return nil, err
	}

	// 9. Deterministic P1-P4 Ontology entity binding (freemail-safe).
	p.mu.RLock()
	cat := p.entityCatalog
	p.mu.RUnlock()
	links := pipeline.ResolveEntities(p.domainDir, cat, pipeline.ResolveInput{
		Subject:              parsed.Message.Subject,
		CleanBodyText:        parsed.Message.CleanBodyText,
		Participants:         allAddrs,
		SignatureCompanyHint: cleanRes.Signature.CompanyHint,
	})

	p.mu.Lock()
	if parsed.RawHTML != "" {
		p.rawHTMLByMsg[res.MessageID] = parsed.RawHTML
	}
	if !containsStr(p.messageIDs[orgID], res.MessageID) {
		p.messageIDs[orgID] = append(p.messageIDs[orgID], res.MessageID)
	}
	if !containsStr(p.threadIDs[orgID], res.ThreadID) {
		p.threadIDs[orgID] = append(p.threadIDs[orgID], res.ThreadID)
	}
	if len(links) > 0 {
		p.entityLinks[res.ThreadID] = links
	}
	if atts, aErr := p.store.ListAttachments(ctx, orgID, res.MessageID); aErr == nil {
		for _, a := range atts {
			if a.ID != "" && a.BlobSHA256 != "" {
				p.cidAttachments[a.ID] = cidAttachmentMeta{
					OrgID:        orgID,
					MessageID:    res.MessageID,
					BlobSHA256:   a.BlobSHA256,
					DeclaredMIME: a.MimeType,
				}
			}
		}
	}
	p.mu.Unlock()

	return res, nil
}

func (p *Plugin) buildACLPrincipals(orgID string, parsed *mailmime.ParsedResult, opts IngestEMLOptions) []storage.MailACLPrincipal {
	p.mu.RLock()
	emailMap := make(map[string]string, len(p.userEmailToID))
	for k, v := range p.userEmailToID {
		emailMap[k] = v
	}
	p.mu.RUnlock()

	var out []storage.MailACLPrincipal
	seen := make(map[string]struct{})
	addUser := func(uid, role string, canBCC bool) {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			return
		}
		k := "user:" + uid + ":" + role
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		out = append(out, storage.MailACLPrincipal{
			OrgID:           orgID,
			PrincipalType:   "user",
			PrincipalID:     uid,
			ParticipantRole: role,
			CanViewBCC:      canBCC,
		})
	}

	if uid, ok := emailMap[strings.ToLower(strings.TrimSpace(parsed.Message.FromAddress))]; ok {
		parsed.Message.SenderUserID = uid
		addUser(uid, "from", true)
	}
	for _, addr := range parsed.Message.ToAddresses {
		if uid, ok := emailMap[strings.ToLower(strings.TrimSpace(addr))]; ok {
			addUser(uid, "to", false)
		}
	}
	for _, addr := range parsed.Message.CcAddresses {
		if uid, ok := emailMap[strings.ToLower(strings.TrimSpace(addr))]; ok {
			addUser(uid, "cc", false)
		}
	}
	for i := range parsed.ExtractedBCC {
		addr := strings.ToLower(strings.TrimSpace(parsed.ExtractedBCC[i].BCCAddress))
		if uid, ok := emailMap[addr]; ok {
			parsed.ExtractedBCC[i].MatchedUserID = uid
			addUser(uid, "bcc", false)
		}
	}
	if opts.MailboxOwnerID != "" {
		addUser(opts.MailboxOwnerID, "mailbox_owner", false)
	}
	if parsed.Message.VisibilityScope == "space_shared" && parsed.Message.SharedSpaceID != "" {
		out = append(out, storage.MailACLPrincipal{
			OrgID:           orgID,
			PrincipalType:   "space_shared",
			PrincipalID:     parsed.Message.SharedSpaceID,
			ParticipantRole: "space_shared",
			CanViewBCC:      false,
		})
	}
	return out
}

func (p *Plugin) isMessageDeleted(orgID, msgID string) bool {
	p.mu.RLock()
	deleted := p.deletedMsgs[orgID+"|"+msgID]
	p.mu.RUnlock()
	return deleted
}

func (p *Plugin) evaluateMessageAccess(ctx context.Context, principal extsdk.Principal, orgID, msgID, action string) (*storage.MailMessage, security.AccessDecision, error) {
	if p.isMessageDeleted(orgID, msgID) {
		return nil, security.AccessDecision{}, security.ErrMailNotFound
	}
	msg, err := p.store.GetMessage(ctx, orgID, msgID)
	if err != nil {
		return nil, security.AccessDecision{}, security.ErrMailNotFound
	}
	aclRows, _ := p.store.ListACLPrincipals(ctx, orgID, msgID)
	secACL := make([]security.ACLEntry, 0, len(aclRows))
	for _, r := range aclRows {
		secACL = append(secACL, security.ACLEntry{
			OrgID:           r.OrgID,
			MessageID:       r.MessageID,
			PrincipalType:   r.PrincipalType,
			PrincipalID:     r.PrincipalID,
			ParticipantRole: security.ParticipantRole(r.ParticipantRole),
			GrantID:         r.GrantID,
			ExpiresAt:       r.ExpiresAt,
		})
	}
	var extDomains []string
	var boundEntities []string
	if thr, tErr := p.store.GetThread(ctx, orgID, msg.ThreadID); tErr == nil && thr != nil {
		extDomains = thr.ExternalDomains
	}
	p.mu.RLock()
	grants := append([]security.DelegatedGrant(nil), p.grants[orgID]...)
	for _, l := range p.entityLinks[msg.ThreadID] {
		boundEntities = append(boundEntities, l.EntityID)
	}
	p.mu.RUnlock()

	target := security.MailAccessTarget{
		OrgID:               orgID,
		MessageID:           msg.ID,
		ThreadID:            msg.ThreadID,
		VisibilityScope:     msg.VisibilityScope,
		SharedSpaceID:       msg.SharedSpaceID,
		DelegationForbidden: msg.VisibilityScope == "vault_isolated",
		ExternalDomains:     extDomains,
		BoundEntityIDs:      boundEntities,
		SentAt:              msg.SentAt,
	}
	evalPrincipal := principal
	if strings.TrimSpace(evalPrincipal.OrgID) == "" {
		evalPrincipal.OrgID = orgID
	}
	dec, err := security.EvaluateMailAccess(ctx, evalPrincipal, target, secACL, grants, p.auditor, action, p.now().UTC())
	if err != nil {
		return nil, security.AccessDecision{}, err
	}
	return msg, dec, nil
}

// DeleteMessage enforces highest-priority Legal Hold (409 MAIL_UNDER_LEGAL_HOLD) before deletion.
func (p *Plugin) DeleteMessage(ctx context.Context, principal extsdk.Principal, orgID, msgID string) error {
	if _, isPub := security.IsPublicChannelPrincipal(principal); isPub || !isAdminPrincipal(principal) {
		return &security.MailSecurityError{HTTPStatus: http.StatusForbidden, Code: "MAIL_FORBIDDEN", Detail: "admin role required for message deletion"}
	}
	if p.isMessageDeleted(orgID, msgID) {
		return security.ErrMailNotFound
	}
	msg, err := p.store.GetMessage(ctx, orgID, msgID)
	if err != nil {
		return security.ErrMailNotFound
	}
	var extDomains []string
	if thr, tErr := p.store.GetThread(ctx, orgID, msg.ThreadID); tErr == nil && thr != nil {
		extDomains = thr.ExternalDomains
	}
	p.mu.RLock()
	holds := append([]security.LegalHold(nil), p.legalHolds[orgID]...)
	p.mu.RUnlock()
	target := security.MailAccessTarget{
		OrgID:           orgID,
		MessageID:       msg.ID,
		ThreadID:        msg.ThreadID,
		VisibilityScope: msg.VisibilityScope,
		ExternalDomains: extDomains,
		SentAt:          msg.SentAt,
	}
	if err := security.GuardDeletion(target, holds); err != nil {
		return err
	}
	now := p.now().UTC()
	if msg.RawEMLSHA256 != "" {
		if err := p.store.ReleaseBlobRef(ctx, orgID, msg.RawEMLSHA256, now); err != nil {
			return err
		}
	}
	if atts, aErr := p.store.ListAttachments(ctx, orgID, msgID); aErr == nil {
		for _, a := range atts {
			if a.BlobSHA256 != "" {
				_ = p.store.ReleaseBlobRef(ctx, orgID, a.BlobSHA256, now)
			}
		}
	}
	// Close deletion lifecycle: tombstone message & purge in-memory timeline/HTML/CID indices.
	p.mu.Lock()
	p.deletedMsgs[orgID+"|"+msgID] = true
	delete(p.rawHTMLByMsg, msgID)
	if ids := p.messageIDs[orgID]; len(ids) > 0 {
		filtered := make([]string, 0, len(ids))
		for _, id := range ids {
			if id != msgID {
				filtered = append(filtered, id)
			}
		}
		p.messageIDs[orgID] = filtered
	}
	for attID, meta := range p.cidAttachments {
		if meta.OrgID == orgID && meta.MessageID == msgID {
			delete(p.cidAttachments, attID)
		}
	}
	p.mu.Unlock()
	return nil
}

// --- HTTP Routes (Wire v2 http.invoke + /apps/ext-mail-archive/* static assets) ---

func (p *Plugin) handleWireHTTP(ctx context.Context, req wireclient.HTTPInvokeParams) (wireclient.HTTPInvokeResult, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		rawPath = "/"
	}

	// 1. Embedded Tone UI static assets at /apps/ext-mail-archive/*
	if rawPath == staticAppPrefix || strings.HasPrefix(rawPath, staticAppPrefix+"/") {
		if method != http.MethodGet && method != http.MethodHead {
			return wireclient.JSONResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"}), nil
		}
		data, ct, ok := ui.ReadAsset(rawPath)
		if !ok {
			return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"error": "asset not found"}), nil
		}
		cc := "public, max-age=300"
		if strings.HasPrefix(ct, "text/html") {
			cc = "no-cache"
		}
		return transparentTextResponse(http.StatusOK, ct, string(data), map[string]string{
			"Cache-Control":          cc,
			"X-Content-Type-Options": "nosniff",
		}), nil
	}

	cleanPath := strings.TrimPrefix(rawPath, routeAPIPrefix)
	cleanPath = "/" + strings.TrimLeft(cleanPath, "/")
	if len(cleanPath) > 1 {
		cleanPath = strings.TrimRight(cleanPath, "/")
	}
	q, _ := url.ParseQuery(req.Query)
	principal := req.Principal
	orgID := effectiveOrgID(principal)

	switch {
	case cleanPath == "/healthz" && method == http.MethodGet:
		return wireclient.JSONResponse(http.StatusOK, map[string]any{
			"healthy":      true,
			"plugin":       p.cfg.Slug,
			"version":      p.cfg.Version,
			"schema":       migrations.SchemaName,
			"storage_mode": p.storageMode,
		}), nil

	case cleanPath == "/webhooks/m365" && (method == http.MethodPost || (method == http.MethodGet && q.Get("validationToken") != "")):
		return p.handleHTTPM365Webhook(ctx, principal, orgID, q, req.Body), nil

	case cleanPath == "/webhooks/gmail" && method == http.MethodPost:
		return p.handleHTTPGmailWebhook(ctx, principal, orgID, q, req.Headers, req.Body), nil

	case cleanPath == "/mailboxes" && method == http.MethodPost:
		return p.handleHTTPCreateMailbox(ctx, principal, orgID, req.Body), nil

	case cleanPath == "/ingest/eml" && method == http.MethodPost:
		return p.handleHTTPIngestEML(ctx, principal, orgID, q, req.Body), nil

	case cleanPath == "/threads" && method == http.MethodGet:
		return p.handleHTTPListThreads(ctx, principal, orgID, q.Get("entity_query")), nil

	case cleanPath == "/search" && method == http.MethodGet:
		return p.handleHTTPSearch(ctx, principal, orgID, q.Get("q")), nil

	case cleanPath == "/proxy-image" && method == http.MethodPost:
		return p.handleHTTPProxyImage(ctx, principal, req.Body), nil

	case strings.HasPrefix(cleanPath, "/cid-bitmaps/") && !strings.Contains(strings.TrimPrefix(cleanPath, "/cid-bitmaps/"), "/") && method == http.MethodGet:
		attID := strings.TrimPrefix(cleanPath, "/cid-bitmaps/")
		return p.handleHTTPGetCIDBitmap(ctx, principal, orgID, attID), nil

	case cleanPath == "/approvals/pending" && method == http.MethodGet:
		return p.handleHTTPPendingApprovals(ctx, principal, orgID), nil

	case strings.HasPrefix(cleanPath, "/approvals/") && strings.HasSuffix(cleanPath, "/decide") && method == http.MethodPost:
		draftID := strings.TrimSuffix(strings.TrimPrefix(cleanPath, "/approvals/"), "/decide")
		return p.handleHTTPDecideApproval(ctx, principal, orgID, draftID, req.Body), nil

	case strings.HasPrefix(cleanPath, "/messages/") && strings.HasSuffix(cleanPath, "/raw.eml") && method == http.MethodGet:
		msgID := strings.TrimSuffix(strings.TrimPrefix(cleanPath, "/messages/"), "/raw.eml")
		return p.handleHTTPDownloadRawEML(ctx, principal, orgID, msgID), nil

	case strings.HasPrefix(cleanPath, "/messages/") && strings.HasSuffix(cleanPath, "/draft-reply") && method == http.MethodPost:
		msgID := strings.TrimSuffix(strings.TrimPrefix(cleanPath, "/messages/"), "/draft-reply")
		return p.handleHTTPCreateDraftReply(ctx, principal, orgID, msgID), nil

	case strings.HasPrefix(cleanPath, "/messages/") && !strings.Contains(strings.TrimPrefix(cleanPath, "/messages/"), "/") && method == http.MethodGet:
		msgID := strings.TrimPrefix(cleanPath, "/messages/")
		allowImages := q.Get("allow_images") == "1" || strings.EqualFold(q.Get("allow_images"), "true")
		return p.handleHTTPGetMessage(ctx, principal, orgID, msgID, allowImages), nil

	case strings.HasPrefix(cleanPath, "/messages/") && !strings.Contains(strings.TrimPrefix(cleanPath, "/messages/"), "/") && method == http.MethodDelete:
		msgID := strings.TrimPrefix(cleanPath, "/messages/")
		if err := p.DeleteMessage(ctx, principal, orgID, msgID); err != nil {
			return securityErrorHTTPResponse(err), nil
		}
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"deleted": true, "message_id": msgID}), nil

	default:
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"code": "NOT_FOUND", "error": "route not found"}), nil
	}
}

// resolveWebhookTarget validates tenant-scoped account/folder bindings so PG17 UUID foreign keys
// never receive non-UUID strings and callers cannot spoof cross-tenant account IDs.
func (p *Plugin) resolveWebhookTarget(ctx context.Context, targetOrg, rawAccountID, rawFolderID string) (accountUUID, folderUUID string, errResp *wireclient.HTTPInvokeResult) {
	if strings.TrimSpace(targetOrg) == "" {
		r := wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_WEBHOOK", "error": "org_id is required"})
		return "", "", &r
	}
	acctIn := strings.TrimSpace(rawAccountID)
	fldIn := strings.TrimSpace(rawFolderID)
	if acctIn != "" {
		acc, err := p.store.GetAccount(ctx, targetOrg, acctIn)
		if err != nil {
			r := wireclient.JSONResponse(http.StatusNotFound, map[string]string{"code": "ACCOUNT_NOT_FOUND", "error": "account_id not found in target org"})
			return "", "", &r
		}
		accountUUID = acc.ID
	}
	if fldIn != "" && accountUUID != "" {
		folders, err := p.store.ListFolders(ctx, targetOrg, accountUUID)
		if err == nil {
			for _, f := range folders {
				if f.ID == fldIn || strings.EqualFold(f.RemoteName, fldIn) {
					folderUUID = f.ID
					break
				}
			}
		}
	}
	return accountUUID, folderUUID, nil
}

func (p *Plugin) handleHTTPM365Webhook(ctx context.Context, _ extsdk.Principal, orgID string, q url.Values, body json.RawMessage) wireclient.HTTPInvokeResult {
	res, err := driver.ValidateM365Webhook(q.Get("validationToken"), p.cfg.M365WebhookClientState, []byte(body))
	if err != nil {
		switch {
		case errors.Is(err, driver.ErrM365WebhookTooLarge):
			return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{"code": "WEBHOOK_TOO_LARGE", "error": err.Error()})
		case errors.Is(err, driver.ErrM365WebhookAuthFailed):
			return wireclient.JSONResponse(http.StatusUnauthorized, map[string]string{"code": "WEBHOOK_UNAUTHORIZED", "error": err.Error()})
		default:
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_WEBHOOK", "error": err.Error()})
		}
	}
	if res.IsHandshake {
		return transparentTextResponse(http.StatusOK, "text/plain; charset=utf-8", res.ValidationToken, map[string]string{
			"X-Content-Type-Options": "nosniff",
			"Cache-Control":          "no-store",
		})
	}
	targetOrg := strings.TrimSpace(orgID)
	if targetOrg == "" {
		targetOrg = strings.TrimSpace(q.Get("org_id"))
	}
	accountID, folderID, errResp := p.resolveWebhookTarget(ctx, targetOrg, q.Get("account_id"), q.Get("folder_id"))
	if errResp != nil {
		return *errResp
	}
	jobs := driver.BuildM365SyncJobs(targetOrg, accountID, folderID, res.Events, p.now())
	enqueued := make([]*storage.MailSyncJob, 0, len(jobs))
	for _, j := range jobs {
		saved, _, jErr := p.store.EnqueueJob(ctx, j)
		if jErr != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"code": "ENQUEUE_FAILED", "error": jErr.Error()})
		}
		if saved != nil {
			enqueued = append(enqueued, saved)
		}
	}
	return wireclient.JSONResponse(http.StatusAccepted, map[string]any{
		"provider": "m365_graph",
		"enqueued": len(enqueued),
		"jobs":     enqueued,
	})
}

func (p *Plugin) handleHTTPGmailWebhook(ctx context.Context, _ extsdk.Principal, orgID string, q url.Values, headers map[string]string, body json.RawMessage) wireclient.HTTPInvokeResult {
	token := strings.TrimSpace(q.Get("token"))
	for k, v := range headers {
		if strings.EqualFold(k, "authorization") && strings.TrimSpace(v) != "" {
			token = strings.TrimSpace(v)
			break
		}
	}
	notif, err := driver.ParseGmailPubSubPush(token, p.cfg.GmailWebhookToken, []byte(body))
	if err != nil {
		switch {
		case errors.Is(err, driver.ErrGmailWebhookTooLarge):
			return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{"code": "WEBHOOK_TOO_LARGE", "error": err.Error()})
		case errors.Is(err, driver.ErrGmailWebhookAuthFailed):
			return wireclient.JSONResponse(http.StatusUnauthorized, map[string]string{"code": "WEBHOOK_UNAUTHORIZED", "error": err.Error()})
		default:
			return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_WEBHOOK", "error": err.Error()})
		}
	}
	targetOrg := strings.TrimSpace(orgID)
	if targetOrg == "" {
		targetOrg = strings.TrimSpace(q.Get("org_id"))
	}
	accountID, folderID, errResp := p.resolveWebhookTarget(ctx, targetOrg, q.Get("account_id"), q.Get("folder_id"))
	if errResp != nil {
		return *errResp
	}
	job := driver.BuildGmailSyncJob(targetOrg, accountID, folderID, notif, p.now())
	saved, created, jErr := p.store.EnqueueJob(ctx, job)
	if jErr != nil {
		return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"code": "ENQUEUE_FAILED", "error": jErr.Error()})
	}
	return wireclient.JSONResponse(http.StatusAccepted, map[string]any{
		"provider":      "gmail_api",
		"email_address": notif.EmailAddress,
		"history_id":    notif.HistoryID,
		"created":       created,
		"job":           saved,
	})
}

func (p *Plugin) handleHTTPCreateMailbox(ctx context.Context, principal extsdk.Principal, orgID string, body json.RawMessage) wireclient.HTTPInvokeResult {
	if _, isPub := security.IsPublicChannelPrincipal(principal); isPub || !isAdminPrincipal(principal) {
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"code": "MAIL_FORBIDDEN", "error": "admin role required"})
	}
	var in struct {
		ProviderPreset string `json:"provider_preset"`
		MailboxAddress string `json:"mailbox_address"`
		AccountKind    string `json:"account_kind"`
		SharedSpaceID  string `json:"shared_space_id"`
		DriverType     string `json:"driver_type"`
	}
	if err := json.Unmarshal(body, &in); err != nil || strings.TrimSpace(in.MailboxAddress) == "" {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_ARGUMENT", "error": "mailbox_address is required"})
	}
	if in.DriverType == "" {
		in.DriverType = "imap"
	}
	if in.AccountKind == "" {
		in.AccountKind = "user"
	}
	acc, err := p.store.UpsertAccount(ctx, storage.MailAccount{
		OrgID:          orgID,
		OriginSpaceID:  principal.SpaceSlug,
		OwnerUserID:    principal.UserID,
		EmailAddress:   in.MailboxAddress,
		AccountKind:    in.AccountKind,
		SharedSpaceID:  in.SharedSpaceID,
		DriverType:     in.DriverType,
		ProviderPreset: firstNonEmpty(in.ProviderPreset, "generic"),
		SyncEnabled:    true,
		Status:         "hot_syncing",
	})
	if err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_ARGUMENT", "error": err.Error()})
	}
	return wireclient.JSONResponse(http.StatusCreated, acc)
}

func (p *Plugin) handleHTTPIngestEML(ctx context.Context, principal extsdk.Principal, orgID string, q url.Values, body json.RawMessage) wireclient.HTTPInvokeResult {
	if _, isPub := security.IsPublicChannelPrincipal(principal); isPub || strings.EqualFold(principal.Role, extsdk.RoleViewer) {
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"code": "MAIL_FORBIDDEN", "error": "write role required"})
	}
	var payload struct {
		RawEML          string `json:"raw_eml"`
		SourceRole      string `json:"source_folder_role"`
		VisibilityScope string `json:"visibility_scope"`
		SharedSpaceID   string `json:"shared_space_id"`
	}
	rawBytes := []byte(body)
	if len(body) > 0 && body[0] == '{' && json.Unmarshal(body, &payload) == nil && payload.RawEML != "" {
		rawBytes = []byte(payload.RawEML)
	}
	if len(rawBytes) == 0 {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_ARGUMENT", "error": "empty eml payload"})
	}
	if int64(len(rawBytes)) > mailmime.DefaultMaxMessageBytes {
		return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{"code": "EML_TOO_LARGE", "error": "eml payload exceeds 128 MiB limit"})
	}
	visScope := firstNonEmpty(payload.VisibilityScope, q.Get("visibility_scope"))
	sharedSpaceID := firstNonEmpty(payload.SharedSpaceID, q.Get("shared_space_id"))
	if visScope == "space_shared" {
		if !canPublishToSharedSpace(principal, sharedSpaceID) {
			return wireclient.JSONResponse(http.StatusForbidden, map[string]string{
				"code":  "MAIL_FORBIDDEN",
				"error": "admin or target space write authorization required for space_shared visibility",
			})
		}
	} else if visScope == "vault_isolated" && !isAdminPrincipal(principal) {
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{
			"code":  "MAIL_FORBIDDEN",
			"error": "admin role required for vault_isolated visibility",
		})
	}
	res, err := p.IngestRawEML(ctx, bytes.NewReader(rawBytes), IngestEMLOptions{
		OrgID:            orgID,
		OriginSpaceID:    principal.SpaceSlug,
		SharedSpaceID:    sharedSpaceID,
		VisibilityScope:  visScope,
		SourceFolderRole: firstNonEmpty(payload.SourceRole, q.Get("source_folder_role")),
		MailboxOwnerID:   principal.UserID,
	})
	if err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INGEST_FAILED", "error": err.Error()})
	}
	return wireclient.JSONResponse(http.StatusCreated, res)
}

func (p *Plugin) handleHTTPListThreads(ctx context.Context, principal extsdk.Principal, orgID, entityQuery string) wireclient.HTTPInvokeResult {
	items, err := p.listVisibleMessages(ctx, principal, orgID, entityQuery)
	if err != nil {
		return securityErrorHTTPResponse(err)
	}
	return wireclient.JSONResponse(http.StatusOK, map[string]any{"items": items})
}

func (p *Plugin) handleHTTPSearch(ctx context.Context, principal extsdk.Principal, orgID, queryText string) wireclient.HTTPInvokeResult {
	hits, err := p.searchVisibleMessages(ctx, principal, orgID, queryText, 50)
	if err != nil {
		return securityErrorHTTPResponse(err)
	}
	return wireclient.JSONResponse(http.StatusOK, map[string]any{"items": hits})
}

func (p *Plugin) handleHTTPGetMessage(ctx context.Context, principal extsdk.Principal, orgID, msgID string, allowImages bool) wireclient.HTTPInvokeResult {
	msg, dec, err := p.evaluateMessageAccess(ctx, principal, orgID, msgID, "read_message")
	if err != nil {
		return securityErrorHTTPResponse(err)
	}

	p.mu.RLock()
	rawHTML := p.rawHTMLByMsg[msg.ID]
	viewerEmail := p.userIDToEmail[principal.UserID]
	p.mu.RUnlock()
	if rawHTML == "" {
		rawHTML = "<pre>" + htmlEscapeMinimal(msg.CleanBodyText) + "</pre>"
	}

	atts, _ := p.store.ListAttachments(ctx, orgID, msg.ID)
	cidByID := make(map[string]storage.MailAttachment, len(atts))
	for _, a := range atts {
		if cid := strings.Trim(strings.TrimSpace(a.ContentID), "<>"); cid != "" {
			cidByID[strings.ToLower(cid)] = a
		}
	}

	san, _ := security.SanitizeEmailHTML(rawHTML, security.SanitizeOptions{
		AllowExternalImages: allowImages,
		CIDResolver: func(contentID string) (*security.CIDAsset, bool) {
			a, ok := cidByID[strings.ToLower(strings.Trim(strings.TrimSpace(contentID), "<>"))]
			if !ok || a.BlobSHA256 == "" {
				return nil, false
			}
			rc, _, err := p.casStore.Get(ctx, orgID, a.BlobSHA256, "")
			if err != nil {
				return nil, false
			}
			defer func() { _ = rc.Close() }()
			data, rErr := io.ReadAll(io.LimitReader(rc, maxProxyImageBytes+1))
			if rErr != nil || len(data) == 0 || int64(len(data)) > maxProxyImageBytes {
				return nil, false
			}
			return &security.CIDAsset{
				ContentID:    contentID,
				DeclaredMIME: a.MimeType,
				Data:         data,
				ProxyID:      a.ID,
			}, true
		},
	})
	srcdoc := security.BuildInnerIframeSrcdoc(san.HTML)

	attOut := make([]map[string]any, 0, len(atts))
	for _, a := range atts {
		if a.DocRoute == string(pipeline.RouteInlineIgnored) {
			continue
		}
		attOut = append(attOut, map[string]any{
			"id":                 a.ID,
			"filename":           a.Filename,
			"mime_type":          a.MimeType,
			"size_bytes":         a.SizeBytes,
			"doc_route":          a.DocRoute,
			"blocked_executable": a.SecurityFlag == "blocked_executable" || a.SecurityFlag == "archive_bomb_suspected" || a.SecurityFlag == "macro_warning",
			"preview_uri":        fmt.Sprintf("fdb://%s/ext:%s/attachment/%s", firstNonEmpty(msg.OriginSpaceID, "default"), p.cfg.Slug, a.ID),
		})
	}

	bccRows, _ := p.store.ListBCCSecrets(ctx, orgID, msg.ID)
	bccAddrs := make([]security.Address, 0, len(bccRows))
	for _, b := range bccRows {
		bccAddrs = append(bccAddrs, security.Address{Email: b.BCCAddress, DisplayName: b.BCCDisplayName})
	}
	bccProj := security.ProjectBCCForRole(dec.EffectiveRole, viewerEmail, bccAddrs)

	resp := map[string]any{
		"id":                      msg.ID,
		"thread_id":               msg.ThreadID,
		"subject":                 msg.Subject,
		"from_address":            msg.FromAddress,
		"from_display":            firstNonEmpty(msg.FromName, msg.FromAddress),
		"to_addresses":            msg.ToAddresses,
		"cc_addresses":            msg.CcAddresses,
		"human_time":              msg.SentAt.UTC().Format("2006-01-02 15:04"),
		"clean_body_text":         msg.CleanBodyText,
		"safe_srcdoc":             srcdoc,
		"blocked_external_images": san.BlockedExternalImages,
		"proxied_cid_bitmaps":     san.ProxiedCIDBitmaps,
		"proxied_external_images": san.ProxiedExternalImages,
		"attachments":             attOut,
		"delegated_access":        dec.CrossPerson,
		"quarantined":             msg.SecurityState == storage.SecurityQuarantined,
		"auth_warning":            msg.SecurityState == storage.SecurityAuthWarning,
		"evidence_summary":        fmt.Sprintf("grade=%s sha256=%s", msg.EvidenceGrade, msg.RawEMLSHA256),
	}
	if len(bccProj.BCC) > 0 {
		resp["bcc"] = bccProj.BCC
	}
	if bccProj.SelfBCC {
		resp["self_bcc"] = true
	}
	return wireclient.JSONResponse(http.StatusOK, resp)
}

func (p *Plugin) handleHTTPDownloadRawEML(ctx context.Context, principal extsdk.Principal, orgID, msgID string) wireclient.HTTPInvokeResult {
	msg, dec, err := p.evaluateMessageAccess(ctx, principal, orgID, msgID, "download_raw_eml")
	if err != nil {
		return securityErrorHTTPResponse(err)
	}
	if msg.RawEMLSHA256 == "" {
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"code": security.ErrCodeMailNotFound, "error": "raw eml artifact not retained"})
	}
	rc, _, err := p.casStore.Get(ctx, orgID, msg.RawEMLSHA256, "")
	if err != nil {
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"code": security.ErrCodeMailNotFound, "error": "raw eml artifact unavailable"})
	}
	defer func() { _ = rc.Close() }()

	limitedRC := io.LimitReader(rc, mailmime.DefaultMaxMessageBytes+1)
	var rawReader io.Reader = limitedRC
	var gzReader *gzip.Reader
	if msg.RawEMLCompressed {
		gzReader, err = gzip.NewReader(limitedRC)
		if err != nil {
			return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"code": "INTERNAL_ERROR", "error": "failed to decompress raw eml"})
		}
		defer func() { _ = gzReader.Close() }()
		rawReader = io.LimitReader(gzReader, mailmime.DefaultMaxMessageBytes+1)
	}

	var out bytes.Buffer
	if _, err := security.SafeEMLRedactor(rawReader, &out, dec.AllowRawBCC); err != nil {
		return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{"code": "INTERNAL_ERROR", "error": "failed to redact raw eml"})
	}
	if int64(out.Len()) > mailmime.DefaultMaxMessageBytes {
		return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{"code": "EML_TOO_LARGE", "error": "decompressed raw eml exceeds safety cap"})
	}

	return transparentBytesResponse(http.StatusOK, "application/octet-stream", out.Bytes(), map[string]string{
		"Content-Disposition":    `attachment; filename="message.eml"`,
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
	})
}

func (p *Plugin) handleHTTPProxyImage(ctx context.Context, principal extsdk.Principal, body json.RawMessage) wireclient.HTTPInvokeResult {
	if _, isPub := security.IsPublicChannelPrincipal(principal); isPub {
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"code": "MAIL_FORBIDDEN", "error": "proxy image unavailable in public channel"})
	}
	var in struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &in); err != nil || strings.TrimSpace(in.URL) == "" {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_ARGUMENT", "error": "url is required"})
	}
	parsedURL, err := url.Parse(strings.TrimSpace(in.URL))
	if err != nil || (parsedURL.Scheme != "https" && parsedURL.Scheme != "http") || parsedURL.Host == "" {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_ARGUMENT", "error": "invalid http(s) url"})
	}
	// Cookie-free, Referer-free, plugin-token-free outbound fetch protected by SafeDialContext.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_ARGUMENT", "error": "invalid request"})
	}
	req.Header.Set("User-Agent", "FDBase-MailImageProxy/1.0")
	req.Header.Set("Accept", "image/png,image/jpeg,image/webp,image/gif")
	resp, err := p.proxyHTTP.Do(req)
	if err != nil {
		if errors.Is(err, security.ErrSSRFBlocked) {
			return securityErrorHTTPResponse(security.ErrSSRFBlocked)
		}
		return wireclient.JSONResponse(http.StatusBadGateway, map[string]string{"code": "PROXY_FETCH_FAILED", "error": "failed to fetch remote image"})
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return wireclient.JSONResponse(http.StatusBadGateway, map[string]string{"code": "PROXY_FETCH_FAILED", "error": fmt.Sprintf("upstream returned %d", resp.StatusCode)})
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyImageBytes+1))
	if err != nil || int64(len(data)) > maxProxyImageBytes {
		return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{"code": "IMAGE_TOO_LARGE", "error": "remote image exceeds 4 MiB cap"})
	}
	safeMIME, ok := security.SniffSafeBitmapMIME(data, resp.Header.Get("Content-Type"))
	if !ok {
		return wireclient.JSONResponse(http.StatusUnsupportedMediaType, map[string]string{"code": "UNSAFE_IMAGE_MIME", "error": "only raster PNG/JPEG/GIF/WEBP images are permitted (SVG forbidden)"})
	}
	return wireclient.JSONResponse(http.StatusOK, map[string]string{
		"mime":   safeMIME,
		"base64": base64.StdEncoding.EncodeToString(data),
	})
}

func (p *Plugin) handleHTTPCreateDraftReply(ctx context.Context, principal extsdk.Principal, orgID, msgID string) wireclient.HTTPInvokeResult {
	if _, isPub := security.IsPublicChannelPrincipal(principal); isPub || strings.EqualFold(principal.Role, extsdk.RoleViewer) {
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"code": "MAIL_FORBIDDEN", "error": "write role required to create reply draft"})
	}
	msg, _, err := p.evaluateMessageAccess(ctx, principal, orgID, msgID, "draft_reply")
	if err != nil {
		return securityErrorHTTPResponse(err)
	}
	if msg.SecurityState == storage.SecurityQuarantined {
		return wireclient.JSONResponse(http.StatusConflict, map[string]string{"code": security.ErrCodeMailInjectionQuarantine, "error": "quarantined message cannot spawn AI reply draft"})
	}
	p.mu.RLock()
	fromMailbox := p.userIDToEmail[principal.UserID]
	p.mu.RUnlock()
	draft := &replyDraftRecord{
		ID:                   "draft_" + newRandHex(8),
		OrgID:                orgID,
		ThreadID:             msg.ThreadID,
		ReplyToMessageID:     msg.ID,
		FromMailboxID:        fromMailbox,
		Subject:              "Re: " + pipeline.NormalizeSubject(msg.Subject),
		To:                   []string{msg.FromAddress},
		Cc:                   msg.CcAddresses,
		VerifiedParticipants: append([]string{msg.FromAddress}, msg.CcAddresses...),
		BodyMarkdown:         fmt.Sprintf("您好，已收到关于「%s」的来信，正在为您核对细节并尽快回复。", msg.Subject),
		EvidenceLabel:        fmt.Sprintf("fdb://%s/ext:%s/message/%s", firstNonEmpty(msg.OriginSpaceID, "default"), p.cfg.Slug, msg.ID),
		Status:               "pending",
		CreatedBy:            principal.UserID,
		CreatedAt:            p.now().UTC(),
	}
	p.mu.Lock()
	p.drafts[orgID] = append(p.drafts[orgID], draft)
	p.mu.Unlock()
	return wireclient.JSONResponse(http.StatusCreated, draft)
}

func (p *Plugin) handleHTTPGetCIDBitmap(ctx context.Context, principal extsdk.Principal, orgID, attID string) wireclient.HTTPInvokeResult {
	p.mu.RLock()
	meta, ok := p.cidAttachments[attID]
	p.mu.RUnlock()
	if !ok || meta.OrgID != orgID {
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"code": security.ErrCodeMailNotFound, "error": "cid bitmap not found"})
	}
	if _, _, err := p.evaluateMessageAccess(ctx, principal, orgID, meta.MessageID, "read_cid_bitmap"); err != nil {
		return securityErrorHTTPResponse(err)
	}
	rc, _, err := p.casStore.Get(ctx, orgID, meta.BlobSHA256, "")
	if err != nil {
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"code": security.ErrCodeMailNotFound, "error": "cid bitmap blob unavailable"})
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, maxProxyImageBytes+1))
	if err != nil || int64(len(data)) > maxProxyImageBytes {
		return wireclient.JSONResponse(http.StatusRequestEntityTooLarge, map[string]string{"code": "IMAGE_TOO_LARGE", "error": "cid bitmap exceeds 4 MiB cap"})
	}
	safeMIME, allowed := security.SniffSafeBitmapMIME(data, meta.DeclaredMIME)
	if !allowed {
		return wireclient.JSONResponse(http.StatusUnsupportedMediaType, map[string]string{"code": "UNSAFE_IMAGE_MIME", "error": "only raster PNG/JPEG/GIF/WEBP images are permitted (SVG forbidden)"})
	}
	return wireclient.JSONResponse(http.StatusOK, map[string]string{
		"mime":   safeMIME,
		"base64": base64.StdEncoding.EncodeToString(data),
	})
}

func (p *Plugin) handleHTTPPendingApprovals(ctx context.Context, principal extsdk.Principal, orgID string) wireclient.HTTPInvokeResult {
	if _, isPub := security.IsPublicChannelPrincipal(principal); isPub {
		return wireclient.JSONResponse(http.StatusOK, map[string]any{"items": []*replyDraftRecord{}})
	}
	p.mu.RLock()
	candidates := append([]*replyDraftRecord(nil), p.drafts[orgID]...)
	p.mu.RUnlock()
	items := make([]*replyDraftRecord, 0)
	for _, d := range candidates {
		if d.Status != "pending" {
			continue
		}
		if d.CreatedBy != principal.UserID && !isAdminPrincipal(principal) {
			continue
		}
		if _, dec, err := p.evaluateMessageAccess(ctx, principal, orgID, d.ReplyToMessageID, "list_approvals"); err == nil && dec.Allowed {
			items = append(items, d)
		}
	}
	return wireclient.JSONResponse(http.StatusOK, map[string]any{"items": items})
}

func (p *Plugin) handleHTTPDecideApproval(ctx context.Context, principal extsdk.Principal, orgID, draftID string, body json.RawMessage) wireclient.HTTPInvokeResult {
	if _, isPub := security.IsPublicChannelPrincipal(principal); isPub || strings.EqualFold(principal.Role, extsdk.RoleViewer) {
		return wireclient.JSONResponse(http.StatusForbidden, map[string]string{"code": "MAIL_FORBIDDEN", "error": "approval requires authenticated write role"})
	}
	var in struct {
		Decision             string   `json:"decision"` // approved|rejected
		FromMailboxID        string   `json:"from_mailbox_id"`
		Subject              string   `json:"subject"`
		To                   []string `json:"to"`
		Cc                   []string `json:"cc"`
		QuotedPrice          string   `json:"quoted_price"`
		BodyMarkdown         string   `json:"body_markdown"`
		BodyHTML             string   `json:"body_html"`
		AttachmentURIs       []string `json:"attachment_uris"`
		ConfirmedNewExternal bool     `json:"confirmed_new_external"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_ARGUMENT", "error": "invalid decision payload"})
	}
	decision := strings.ToLower(strings.TrimSpace(in.Decision))
	if decision != "approved" && decision != "rejected" {
		return wireclient.JSONResponse(http.StatusBadRequest, map[string]string{"code": "INVALID_ARGUMENT", "error": "decision must be approved or rejected"})
	}

	p.mu.RLock()
	var target *replyDraftRecord
	for _, d := range p.drafts[orgID] {
		if d.ID == draftID {
			target = d
			break
		}
	}
	p.mu.RUnlock()
	if target == nil {
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"code": security.ErrCodeMailNotFound, "error": "draft not found"})
	}
	if target.CreatedBy != principal.UserID && !isAdminPrincipal(principal) {
		return wireclient.JSONResponse(http.StatusNotFound, map[string]string{"code": security.ErrCodeMailNotFound, "error": "draft not found"})
	}
	if _, _, err := p.evaluateMessageAccess(ctx, principal, orgID, target.ReplyToMessageID, "decide_approval"); err != nil {
		return securityErrorHTTPResponse(err)
	}

	// Server-side secondary confirmation guard against newly introduced unverified external recipients.
	if decision == "approved" && !in.ConfirmedNewExternal {
		verified := make(map[string]bool, len(target.VerifiedParticipants))
		for _, v := range target.VerifiedParticipants {
			verified[strings.ToLower(strings.TrimSpace(v))] = true
		}
		var unverified []string
		for _, addr := range append(append([]string(nil), in.To...), in.Cc...) {
			norm := strings.ToLower(strings.TrimSpace(addr))
			if norm != "" && strings.Contains(norm, "@") && !verified[norm] {
				unverified = append(unverified, norm)
			}
		}
		if len(unverified) > 0 {
			return wireclient.JSONResponse(http.StatusPreconditionRequired, map[string]any{
				"code":                 "UNVERIFIED_EXTERNAL_RECIPIENT",
				"error":                "secondary confirmation required for new external recipients",
				"unverified_addresses": unverified,
			})
		}
	}

	now := p.now().UTC()
	p.mu.Lock()
	defer p.mu.Unlock()
	if target.Status != "pending" {
		return wireclient.JSONResponse(http.StatusConflict, map[string]string{"code": "DRAFT_ALREADY_DECIDED", "error": "draft has already been decided"})
	}
	if strings.TrimSpace(in.FromMailboxID) != "" {
		target.FromMailboxID = strings.TrimSpace(in.FromMailboxID)
	}
	if strings.TrimSpace(in.Subject) != "" {
		target.Subject = strings.TrimSpace(in.Subject)
	}
	if len(in.To) > 0 {
		target.To = in.To
	}
	if in.Cc != nil {
		target.Cc = in.Cc
	}
	target.QuotedPrice = in.QuotedPrice
	if strings.TrimSpace(in.BodyMarkdown) != "" {
		target.BodyMarkdown = in.BodyMarkdown
	}
	if in.BodyHTML != "" {
		target.BodyHTML = in.BodyHTML
	}
	if in.AttachmentURIs != nil {
		target.AttachmentURIs = in.AttachmentURIs
	}
	target.DecidedBy = principal.UserID
	target.DecidedAt = &now
	if decision == "rejected" {
		target.Status = "rejected"
		return wireclient.JSONResponse(http.StatusOK, target)
	}
	// Compute canonical approved_payload_hash matching channel-email.ComputeApprovedPayloadHash byte-for-byte.
	// ext-mail-archive NEVER sends SMTP directly (strict CQRS boundary).
	target.ApprovedPayloadHash = ComputeApprovedPayloadHash(CanonicalOutboundPayload{
		FromMailboxID:  target.FromMailboxID,
		ToEmails:       target.To,
		CcEmails:       target.Cc,
		Subject:        target.Subject,
		BodyMarkdown:   target.BodyMarkdown,
		BodyHTML:       target.BodyHTML,
		AttachmentURIs: target.AttachmentURIs,
	})
	target.Status = "approved_pending_dispatch"
	return wireclient.JSONResponse(http.StatusOK, target)
}

// --- Wire v2 Tools (9 core tools) ---

func MailArchiveToolSpecs(pluginSlug string) []extsdk.ToolSpec {
	return []extsdk.ToolSpec{
		{Name: ToolMailSearch, Title: "检索客户邮件档案", Description: "ACL-scoped hybrid search over archived email threads and messages.", PluginSlug: pluginSlug, RiskLevel: extsdk.RiskL0, ReadOnly: true, RequiredScopes: []string{"space:read"}},
		{Name: ToolMailGetThread, Title: "获取邮件往来线程", Description: "Retrieve incremental clean messages and attachments for a thread with strict ACL.", PluginSlug: pluginSlug, RiskLevel: extsdk.RiskL0, ReadOnly: true, RequiredScopes: []string{"space:read"}},
		{Name: ToolMailGetMessage, Title: "查看单封邮件详情", Description: "Retrieve sanitized message content and role-filtered BCC view.", PluginSlug: pluginSlug, RiskLevel: extsdk.RiskL0, ReadOnly: true, RequiredScopes: []string{"space:read"}},
		{Name: ToolMailListCommitments, Title: "查询邮件承诺账本", Description: "List actionable commitments extracted from emails with verifiable fdb:// line anchors.", PluginSlug: pluginSlug, RiskLevel: extsdk.RiskL0, ReadOnly: true, RequiredScopes: []string{"space:read"}},
		{Name: ToolMailListAttachments, Title: "查询邮件附件列表", Description: "List deduplicated CAS attachments for an accessible email message.", PluginSlug: pluginSlug, RiskLevel: extsdk.RiskL0, ReadOnly: true, RequiredScopes: []string{"space:read"}},
		{Name: ToolMailDraftReply, Title: "拟定 AI 回复草稿", Description: "Generate a pending HITL reply draft (never sends directly without L1 approval).", PluginSlug: pluginSlug, RiskLevel: extsdk.RiskL1, ReadOnly: false, RequiredScopes: []string{"space:write"}},
		{Name: ToolMailExportHandoverBundle, Title: "导出离职客户交接数据包", Description: "Export audited customer email interactions and open promises for ext-atomic-handover.", PluginSlug: pluginSlug, RiskLevel: extsdk.RiskL1, ReadOnly: true, RequiredScopes: []string{"space:admin"}},
		{Name: ToolMailSyncNow, Title: "触发邮箱增量同步", Description: "Enqueue a high-priority realtime sync job in PG17 mail_sync_jobs.", PluginSlug: pluginSlug, RiskLevel: extsdk.RiskL1, ReadOnly: false, RequiredScopes: []string{"space:write"}},
		{Name: ToolMailApplyLegalHold, Title: "施加法务合规冻结", Description: "Place an active Legal Hold blocking automated retention expiry and hard deletion (409).", PluginSlug: pluginSlug, RiskLevel: extsdk.RiskL2, ReadOnly: false, RequiredScopes: []string{"space:admin"}},
	}
}

func (p *Plugin) executeTool(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	orgID := effectiveOrgID(inv.Principal)
	switch inv.ToolName {
	case ToolMailSearch:
		var args struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		_ = json.Unmarshal(inv.Arguments, &args)
		hits, err := p.searchVisibleMessages(ctx, inv.Principal, orgID, args.Query, args.Limit)
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		raw, _ := json.Marshal(map[string]any{"items": hits, "count": len(hits)})
		return &extsdk.ToolResult{Content: fmt.Sprintf("找到 %d 条有权查看的邮件记录。", len(hits)), Data: raw}, nil

	case ToolMailGetThread:
		var args struct {
			ThreadID string `json:"thread_id"`
		}
		if err := json.Unmarshal(inv.Arguments, &args); err != nil || args.ThreadID == "" {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "thread_id is required"}
		}
		msgs, err := p.store.ListMessagesByThread(ctx, orgID, args.ThreadID)
		if err != nil {
			return &extsdk.ToolResult{Content: security.ErrMailNotFound.Error(), IsError: true}, nil
		}
		var visible []map[string]any
		for _, m := range msgs {
			if _, dec, aErr := p.evaluateMessageAccess(ctx, inv.Principal, orgID, m.ID, "get_thread"); aErr == nil && dec.Allowed {
				visible = append(visible, map[string]any{
					"id": m.ID, "subject": m.Subject, "from": m.FromAddress, "clean_body_text": m.CleanBodyText, "sent_at": m.SentAt,
				})
			}
		}
		if len(visible) == 0 {
			return &extsdk.ToolResult{Content: security.ErrMailNotFound.Error(), IsError: true}, nil
		}
		raw, _ := json.Marshal(map[string]any{"thread_id": args.ThreadID, "messages": visible})
		return &extsdk.ToolResult{Content: fmt.Sprintf("线程 %s 共 %d 封可见邮件。", args.ThreadID, len(visible)), Data: raw}, nil

	case ToolMailGetMessage:
		var args struct {
			MessageID string `json:"message_id"`
		}
		if err := json.Unmarshal(inv.Arguments, &args); err != nil || args.MessageID == "" {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "message_id is required"}
		}
		httpRes := p.handleHTTPGetMessage(ctx, inv.Principal, orgID, args.MessageID, false)
		if httpRes.StatusCode >= 400 {
			return &extsdk.ToolResult{Content: string(httpRes.Body), IsError: true}, nil
		}
		return &extsdk.ToolResult{Content: "已读取脱敏邮件详情。", Data: httpRes.Body}, nil

	case ToolMailListCommitments:
		var args struct {
			CustomerID string `json:"customer_id"`
		}
		_ = json.Unmarshal(inv.Arguments, &args)
		p.mu.RLock()
		all := append([]mailCommitmentRecord(nil), p.commitments[orgID]...)
		p.mu.RUnlock()
		var out []mailCommitmentRecord
		for _, c := range all {
			if args.CustomerID != "" && c.CustomerID != args.CustomerID {
				continue
			}
			if _, dec, aErr := p.evaluateMessageAccess(ctx, inv.Principal, orgID, c.MessageID, "list_commitments"); aErr == nil && dec.Allowed {
				out = append(out, c)
			}
		}
		raw, _ := json.Marshal(map[string]any{"items": out})
		return &extsdk.ToolResult{Content: fmt.Sprintf("共 %d 条邮件承诺记录。", len(out)), Data: raw}, nil

	case ToolMailListAttachments:
		var args struct {
			MessageID string `json:"message_id"`
		}
		if err := json.Unmarshal(inv.Arguments, &args); err != nil || args.MessageID == "" {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "message_id is required"}
		}
		if _, _, err := p.evaluateMessageAccess(ctx, inv.Principal, orgID, args.MessageID, "list_attachments"); err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		atts, _ := p.store.ListAttachments(ctx, orgID, args.MessageID)
		raw, _ := json.Marshal(map[string]any{"items": atts})
		return &extsdk.ToolResult{Content: fmt.Sprintf("共 %d 个附件。", len(atts)), Data: raw}, nil

	case ToolMailDraftReply:
		var args struct {
			MessageID string `json:"message_id"`
		}
		if err := json.Unmarshal(inv.Arguments, &args); err != nil || args.MessageID == "" {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "message_id is required"}
		}
		httpRes := p.handleHTTPCreateDraftReply(ctx, inv.Principal, orgID, args.MessageID)
		if httpRes.StatusCode >= 400 {
			return &extsdk.ToolResult{Content: string(httpRes.Body), IsError: true}, nil
		}
		return &extsdk.ToolResult{Content: "已生成待审批 AI 回复草稿（须经人类确认后由 channel-email 外发）。", Data: httpRes.Body}, nil

	case ToolMailExportHandoverBundle:
		var args struct {
			HandoverPlanID     string   `json:"handover_plan_id"`
			FromEmployeeEmail  string   `json:"from_employee_email"`
			AllowedCustomerIDs []string `json:"allowed_customer_ids"`
		}
		if err := json.Unmarshal(inv.Arguments, &args); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
		}
		if _, isPub := security.IsPublicChannelPrincipal(inv.Principal); isPub {
			return &extsdk.ToolResult{Content: "handover export forbidden in public channel", IsError: true}, nil
		}
		threads, commitments := p.collectHandoverSources(ctx, orgID, args.FromEmployeeEmail)
		auditBridge := &handoverAuditBridge{orgID: orgID, sink: p.auditor, now: p.now}
		bundle, err := pipeline.BuildHandoverPlaybookBundle(
			ctx,
			auditBridge,
			inv.Principal.UserID,
			isAdminPrincipal(inv.Principal),
			args.HandoverPlanID,
			args.FromEmployeeEmail,
			args.AllowedCustomerIDs,
			threads,
			commitments,
		)
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		raw, _ := json.Marshal(bundle)
		return &extsdk.ToolResult{
			Content: fmt.Sprintf("已导出交接数据包（%d 条客户往来，%d 条未关闭承诺）。", len(bundle.Interactions), len(bundle.Promises)),
			Data:    raw,
		}, nil

	case ToolMailSyncNow:
		if _, isPub := security.IsPublicChannelPrincipal(inv.Principal); isPub || strings.EqualFold(inv.Principal.Role, extsdk.RoleViewer) {
			return &extsdk.ToolResult{Content: "MAIL_FORBIDDEN: write role required to trigger mail sync", IsError: true}, nil
		}
		var args struct {
			AccountID string `json:"account_id"`
			FolderID  string `json:"folder_id"`
		}
		_ = json.Unmarshal(inv.Arguments, &args)
		job, created, err := p.store.EnqueueJob(ctx, storage.MailSyncJob{
			OrgID:     orgID,
			AccountID: args.AccountID,
			FolderID:  args.FolderID,
			JobType:   "incremental",
			Priority:  storage.PriorityRealtime,
			DedupeKey: fmt.Sprintf("syncnow:%s:%s:%d", args.AccountID, args.FolderID, p.now().Unix()/60),
			RunAfter:  p.now().UTC(),
		})
		if err != nil {
			return &extsdk.ToolResult{Content: err.Error(), IsError: true}, nil
		}
		raw, _ := json.Marshal(map[string]any{"job": job, "created": created})
		return &extsdk.ToolResult{Content: "已入队高优实时增量同步作业。", Data: raw}, nil

	case ToolMailApplyLegalHold:
		if _, isPub := security.IsPublicChannelPrincipal(inv.Principal); isPub || !isAdminPrincipal(inv.Principal) {
			return &extsdk.ToolResult{Content: "admin role required to apply legal hold", IsError: true}, nil
		}
		var args struct {
			CaseRef      string `json:"case_ref"`
			ThreadID     string `json:"thread_id"`
			TargetDomain string `json:"target_domain"`
		}
		if err := json.Unmarshal(inv.Arguments, &args); err != nil || strings.TrimSpace(args.CaseRef) == "" {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "case_ref is required"}
		}
		hold := security.LegalHold{
			ID:           "lh_" + newRandHex(8),
			OrgID:        orgID,
			CaseRef:      args.CaseRef,
			Active:       true,
			ThreadID:     args.ThreadID,
			TargetDomain: args.TargetDomain,
		}
		p.AddLegalHold(hold)
		raw, _ := json.Marshal(hold)
		return &extsdk.ToolResult{Content: fmt.Sprintf("已施加法务冻结 %s（案号 %s）。", hold.ID, hold.CaseRef), Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeMethodNotFound, Message: fmt.Sprintf("unknown mail tool %q", inv.ToolName)}
	}
}

// --- Ontology Wire Provider (ontology.query & ontology.get) ---

func (p *Plugin) handleOntologyQuery(ctx context.Context, req extsdk.OntologyQueryRequest) (*extsdk.OntologyQueryResponse, error) {
	orgID := effectiveOrgID(req.Principal)
	records := make([]extsdk.WireOntologyRecord, 0)

	switch req.ResourceType {
	case "thread", "email_thread":
		p.mu.RLock()
		tids := append([]string(nil), p.threadIDs[orgID]...)
		p.mu.RUnlock()
		for _, tid := range tids {
			thr, err := p.store.GetThread(ctx, orgID, tid)
			if err != nil || thr == nil {
				continue
			}
			msgs, _ := p.store.ListMessagesByThread(ctx, orgID, tid)
			allowedReaders := make([]string, 0, 2)
			visible := false
			for _, m := range msgs {
				if _, dec, aErr := p.evaluateMessageAccess(ctx, req.Principal, orgID, m.ID, "ontology_query"); aErr == nil && dec.Allowed {
					visible = true
					if _, isPub := security.IsPublicChannelPrincipal(req.Principal); !isPub && req.Principal.UserID != "" {
						allowedReaders = append(allowedReaders, req.Principal.UserID)
					}
					break
				}
			}
			if !visible {
				continue
			}
			props := map[string]any{
				"id":                    thr.ID,
				"thread_id":             thr.ID,
				"normalized_subject":    thr.NormalizedSubject,
				"visibility_scope":      thr.VisibilityScope,
				"shared_space_id":       thr.SharedSpaceID,
				"primary_customer_id":   thr.PrimaryCustomerID,
				"primary_deal_id":       thr.PrimaryDealID,
				"primary_order_id":      thr.PrimaryOrderID,
				"authorized_reader_ids": allowedReaders,
				"participants_public":   thr.ParticipantsPublic,
				"external_domains":      thr.ExternalDomains,
				"first_sent_at":         thr.FirstSentAt.UTC().Format(time.RFC3339),
				"last_sent_at":          thr.LastSentAt.UTC().Format(time.RFC3339),
				"message_count":         thr.MessageCount,
				"open_commitment_cnt":   thr.OpenCommitmentCnt,
				"has_attachments":       thr.HasAttachments,
				"intent":                thr.Intent,
				"sentiment":             thr.Sentiment,
				"summary_zh":            thr.SummaryZH,
			}
			records = append(records, extsdk.WireOntologyRecord{
				ID:         thr.ID,
				Properties: props,
			})
		}

	case "message", "email_message":
		p.mu.RLock()
		mids := append([]string(nil), p.messageIDs[orgID]...)
		p.mu.RUnlock()
		for _, mid := range mids {
			msg, dec, err := p.evaluateMessageAccess(ctx, req.Principal, orgID, mid, "ontology_query")
			if err != nil || !dec.Allowed {
				continue
			}
			var readers []string
			if _, isPub := security.IsPublicChannelPrincipal(req.Principal); !isPub && req.Principal.UserID != "" {
				readers = []string{req.Principal.UserID}
			}
			props := map[string]any{
				"id":                    msg.ID,
				"message_id":            msg.ID,
				"thread_id":             msg.ThreadID,
				"visibility_scope":      msg.VisibilityScope,
				"shared_space_id":       msg.SharedSpaceID,
				"authorized_reader_ids": readers,
				"sender_user_id":        msg.SenderUserID,
				"rfc_message_id":        msg.RFCMessageID,
				"direction":             msg.Direction,
				"from_address":          msg.FromAddress,
				"from_name":             msg.FromName,
				"to_addresses":          msg.ToAddresses,
				"cc_addresses":          msg.CcAddresses,
				"subject":               msg.Subject,
				"clean_body_text":       msg.CleanBodyText,
				"sent_at":               msg.SentAt.UTC().Format(time.RFC3339),
				"evidence_grade":        msg.EvidenceGrade,
				"dkim_spf_status":       msg.DKIMSPFStatus,
				"security_state":        msg.SecurityState,
				"has_attachments":       msg.HasAttachments,
			}
			// Never expose bcc_emails unless From or compliance auditor.
			if dec.AllowRawBCC {
				bccs, _ := p.store.ListBCCSecrets(ctx, orgID, msg.ID)
				vals := make([]string, 0, len(bccs))
				for _, b := range bccs {
					vals = append(vals, b.BCCAddress)
				}
				props["bcc_emails"] = vals
			}
			records = append(records, extsdk.WireOntologyRecord{ID: msg.ID, Properties: props})
		}

	case "attachment", "email_attachment":
		p.mu.RLock()
		mids := append([]string(nil), p.messageIDs[orgID]...)
		p.mu.RUnlock()
		for _, mid := range mids {
			msg, dec, err := p.evaluateMessageAccess(ctx, req.Principal, orgID, mid, "ontology_query")
			if err != nil || !dec.Allowed {
				continue
			}
			var readers []string
			if _, isPub := security.IsPublicChannelPrincipal(req.Principal); !isPub && req.Principal.UserID != "" {
				readers = []string{req.Principal.UserID}
			}
			atts, _ := p.store.ListAttachments(ctx, orgID, mid)
			for _, a := range atts {
				props := map[string]any{
					"id":                    a.ID,
					"message_id":            a.MessageID,
					"visibility_scope":      msg.VisibilityScope,
					"shared_space_id":       msg.SharedSpaceID,
					"authorized_reader_ids": readers,
					"filename":              a.Filename,
					"mime_type":             a.MimeType,
					"size_bytes":            a.SizeBytes,
					"blob_sha256":           a.BlobSHA256,
					"is_inline":             a.IsInline,
					"security_flag":         a.SecurityFlag,
					"doc_route":             a.DocRoute,
				}
				records = append(records, extsdk.WireOntologyRecord{ID: a.ID, Properties: props})
			}
		}

	case "commitment", "mail_commitment":
		p.mu.RLock()
		cmts := append([]mailCommitmentRecord(nil), p.commitments[orgID]...)
		p.mu.RUnlock()
		for _, c := range cmts {
			msg, dec, err := p.evaluateMessageAccess(ctx, req.Principal, orgID, c.MessageID, "ontology_query")
			if err != nil || !dec.Allowed {
				continue
			}
			var readers []string
			if _, isPub := security.IsPublicChannelPrincipal(req.Principal); !isPub && req.Principal.UserID != "" {
				readers = []string{req.Principal.UserID}
			}
			props := map[string]any{
				"id":                    c.ID,
				"thread_id":             c.ThreadID,
				"message_id":            c.MessageID,
				"visibility_scope":      msg.VisibilityScope,
				"shared_space_id":       msg.SharedSpaceID,
				"authorized_reader_ids": readers,
				"customer_id":           c.CustomerID,
				"direction":             c.Direction,
				"description":           c.Description,
				"due_date":              c.DueDate,
				"severity":              c.Severity,
				"status":                c.Status,
				"source_anchor":         c.SourceAnchor,
			}
			records = append(records, extsdk.WireOntologyRecord{ID: c.ID, Properties: props})
		}

	default:
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: fmt.Sprintf("unsupported ontology resource_type %q", req.ResourceType)}
	}

	total := len(records)
	if req.Offset > 0 {
		if req.Offset >= len(records) {
			records = records[:0]
		} else {
			records = records[req.Offset:]
		}
	}
	if req.Limit > 0 && req.Limit < len(records) {
		records = records[:req.Limit]
	}

	return &extsdk.OntologyQueryResponse{
		Records: records,
		Total:   total,
	}, nil
}

func (p *Plugin) handleOntologyGet(ctx context.Context, req extsdk.OntologyGetRequest) (*extsdk.OntologyGetResponse, error) {
	rt := req.ResourceType
	if rt == "" {
		rt = req.ObjectType
	}
	qRes, err := p.handleOntologyQuery(ctx, extsdk.OntologyQueryRequest{
		ResourceType: rt,
		ObjectType:   req.ObjectType,
		SpaceID:      req.SpaceID,
		SpaceSlug:    req.SpaceSlug,
		Principal:    req.Principal,
	})
	if err != nil {
		return nil, err
	}
	for i := range qRes.Records {
		if qRes.Records[i].ID == req.ObjectID {
			rec := qRes.Records[i]
			return &extsdk.OntologyGetResponse{Record: &rec, Found: true}, nil
		}
	}
	return &extsdk.OntologyGetResponse{Record: nil, Found: false}, nil
}

// --- Helpers ---

func (p *Plugin) listVisibleMessages(ctx context.Context, principal extsdk.Principal, orgID, entityQuery string) ([]map[string]any, error) {
	p.mu.RLock()
	mids := append([]string(nil), p.messageIDs[orgID]...)
	p.mu.RUnlock()
	qLower := strings.ToLower(strings.TrimSpace(entityQuery))
	items := make([]map[string]any, 0, len(mids))
	for _, mid := range mids {
		msg, dec, err := p.evaluateMessageAccess(ctx, principal, orgID, mid, "list_threads")
		if err != nil {
			var secErr *security.MailSecurityError
			if errors.As(err, &secErr) && secErr.HTTPStatus == http.StatusServiceUnavailable {
				return nil, err
			}
			continue
		}
		if qLower != "" {
			matched := strings.Contains(strings.ToLower(msg.Subject+" "+msg.FromAddress+" "+msg.CleanBodyText), qLower)
			p.mu.RLock()
			for _, l := range p.entityLinks[msg.ThreadID] {
				if strings.Contains(strings.ToLower(l.EntityType+" "+l.EntityID+" "+l.MatchedBy), qLower) {
					matched = true
					break
				}
			}
			p.mu.RUnlock()
			if !matched {
				continue
			}
		}
		items = append(items, map[string]any{
			"id":               msg.ID,
			"thread_id":        msg.ThreadID,
			"subject":          msg.Subject,
			"sender_name":      firstNonEmpty(msg.FromName, msg.FromAddress),
			"summary":          msg.Snippet,
			"human_time":       msg.SentAt.UTC().Format("2006-01-02 15:04"),
			"delegated_access": dec.CrossPerson,
			"quarantined":      msg.SecurityState == storage.SecurityQuarantined,
			"auth_warning":     msg.SecurityState == storage.SecurityAuthWarning,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i]["human_time"].(string) > items[j]["human_time"].(string)
	})
	return items, nil
}

func (p *Plugin) searchVisibleMessages(ctx context.Context, principal extsdk.Principal, orgID, queryText string, limit int) ([]map[string]any, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	pubSpaceID, isPub := security.IsPublicChannelPrincipal(principal)
	q := storage.SearchQuery{
		OrgID:     orgID,
		QueryText: queryText,
		Limit:     limit,
	}
	if isPub {
		q.PrincipalType = "space_shared"
		q.PrincipalID = pubSpaceID
	} else {
		q.PrincipalType = "user"
		q.PrincipalID = principal.UserID
	}

	msgs, err := p.store.SearchMessages(ctx, q)
	if err != nil {
		return nil, err
	}
	// Also scan messages accessible via delegated grants for non-public principals.
	seen := make(map[string]bool, len(msgs))
	out := make([]map[string]any, 0, len(msgs))
	appendHit := func(m storage.MailMessage, dec security.AccessDecision) {
		if seen[m.ID] {
			return
		}
		seen[m.ID] = true
		out = append(out, map[string]any{
			"message_id":       m.ID,
			"thread_id":        m.ThreadID,
			"subject":          m.Subject,
			"snippet":          m.Snippet,
			"human_time":       m.SentAt.UTC().Format("2006-01-02 15:04"),
			"delegated_access": dec.CrossPerson,
		})
	}
	for _, m := range msgs {
		if _, dec, aErr := p.evaluateMessageAccess(ctx, principal, orgID, m.ID, "search_mail"); aErr == nil && dec.Allowed {
			appendHit(m, dec)
		}
	}
	if !isPub {
		p.mu.RLock()
		hasGrants := len(p.grants[orgID]) > 0
		mids := append([]string(nil), p.messageIDs[orgID]...)
		p.mu.RUnlock()
		if hasGrants {
			qLower := strings.ToLower(strings.TrimSpace(queryText))
			for _, mid := range mids {
				if seen[mid] {
					continue
				}
				m, dec, aErr := p.evaluateMessageAccess(ctx, principal, orgID, mid, "search_mail")
				if aErr != nil {
					var secErr *security.MailSecurityError
					if errors.As(aErr, &secErr) && secErr.HTTPStatus == http.StatusServiceUnavailable {
						return nil, aErr
					}
					continue
				}
				if qLower == "" || strings.Contains(strings.ToLower(m.Subject+" "+m.CleanBodyText+" "+m.FromAddress), qLower) {
					appendHit(*m, dec)
				}
			}
		}
	}
	return out, nil
}

func (p *Plugin) collectHandoverSources(ctx context.Context, orgID, fromEmployeeEmail string) ([]pipeline.HandoverThreadSource, []pipeline.HandoverCommitmentSource) {
	fromNorm := strings.ToLower(strings.TrimSpace(fromEmployeeEmail))
	if fromNorm == "" {
		return nil, nil
	}
	p.mu.RLock()
	tids := append([]string(nil), p.threadIDs[orgID]...)
	linksMap := make(map[string][]pipeline.EntityLink, len(p.entityLinks))
	for k, v := range p.entityLinks {
		linksMap[k] = append([]pipeline.EntityLink(nil), v...)
	}
	cmts := append([]mailCommitmentRecord(nil), p.commitments[orgID]...)
	fromUserID := p.userEmailToID[fromNorm]
	p.mu.RUnlock()

	type threadHandoverFlags struct {
		included        bool
		isVaultIsolated bool
		containsOnlyBCC bool
	}
	threadFlags := make(map[string]threadHandoverFlags, len(tids))
	var threads []pipeline.HandoverThreadSource
	for _, tid := range tids {
		thr, err := p.store.GetThread(ctx, orgID, tid)
		if err != nil || thr == nil {
			continue
		}
		msgs, _ := p.store.ListMessagesByThread(ctx, orgID, tid)
		hasDirectNonBCC := false
		hasBCC := false
		for _, m := range msgs {
			if p.isMessageDeleted(orgID, m.ID) {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(m.FromAddress), fromNorm) {
				hasDirectNonBCC = true
			}
			for _, addr := range m.ToAddresses {
				if strings.EqualFold(strings.TrimSpace(addr), fromNorm) {
					hasDirectNonBCC = true
				}
			}
			for _, addr := range m.CcAddresses {
				if strings.EqualFold(strings.TrimSpace(addr), fromNorm) {
					hasDirectNonBCC = true
				}
			}
			bccRows, _ := p.store.ListBCCSecrets(ctx, orgID, m.ID)
			for _, b := range bccRows {
				if strings.EqualFold(strings.TrimSpace(b.BCCAddress), fromNorm) || (fromUserID != "" && b.MatchedUserID == fromUserID) {
					hasBCC = true
				}
			}
			if fromUserID != "" && !hasDirectNonBCC {
				if aclRows, aErr := p.store.ListACLPrincipals(ctx, orgID, m.ID); aErr == nil {
					for _, a := range aclRows {
						if a.PrincipalType != "user" || a.PrincipalID != fromUserID {
							continue
						}
						switch a.ParticipantRole {
						case "from", "to", "cc":
							hasDirectNonBCC = true
						case "bcc":
							hasBCC = true
						}
					}
				}
			}
		}
		// Strictly scope handover export to threads where fromEmployeeEmail actually participated.
		if !hasDirectNonBCC && !hasBCC {
			continue
		}
		containsOnlyBCC := !hasDirectNonBCC && hasBCC
		isVault := thr.VisibilityScope == "vault_isolated"
		threadFlags[tid] = threadHandoverFlags{
			included:        true,
			isVaultIsolated: isVault,
			containsOnlyBCC: containsOnlyBCC,
		}

		custID := thr.PrimaryCustomerID
		if custID == "" {
			for _, l := range linksMap[tid] {
				if l.EntityType == "customer" {
					custID = l.EntityID
					break
				}
			}
		}
		threads = append(threads, pipeline.HandoverThreadSource{
			ThreadID:        thr.ID,
			SpaceSlug:       firstNonEmpty(thr.OriginSpaceID, "default"),
			Subject:         thr.NormalizedSubject,
			CustomerID:      custID,
			OccurredAtISO:   thr.LastSentAt.UTC().Format(time.RFC3339),
			SummaryZH:       firstNonEmpty(thr.SummaryZH, thr.NormalizedSubject),
			Sentiment:       thr.Sentiment,
			IsVaultIsolated: isVault,
			ContainsOnlyBCC: containsOnlyBCC,
		})
	}
	var outCmts []pipeline.HandoverCommitmentSource
	for _, c := range cmts {
		tf, ok := threadFlags[c.ThreadID]
		if !ok || !tf.included || p.isMessageDeleted(orgID, c.MessageID) {
			continue
		}
		outCmts = append(outCmts, pipeline.HandoverCommitmentSource{
			CommitmentID:    c.ID,
			ThreadID:        c.ThreadID,
			CustomerID:      c.CustomerID,
			Description:     c.Description,
			DueDate:         c.DueDate,
			Severity:        c.Severity,
			Status:          c.Status,
			SourceAnchor:    c.SourceAnchor,
			IsVaultIsolated: tf.isVaultIsolated,
			ContainsOnlyBCC: tf.containsOnlyBCC,
		})
	}
	return threads, outCmts
}

type handoverAuditBridge struct {
	orgID string
	sink  security.AuditSink
	now   func() time.Time
}

func (b *handoverAuditBridge) RecordHandoverExport(ctx context.Context, actorUserID, planID, fromEmployee string, customerIDs []string) error {
	if b.sink == nil {
		return security.ErrAuditUnavailable
	}
	return b.sink.RecordAccess(ctx, security.AuditRecord{
		OrgID:              b.orgID,
		ActorUserID:        actorUserID,
		TargetMailboxOwner: fromEmployee,
		GrantID:            planID,
		Action:             "export_handover_bundle",
		Reason:             strings.Join(customerIDs, ","),
		Timestamp:          b.now().UTC(),
	})
}

func securityErrorHTTPResponse(err error) wireclient.HTTPInvokeResult {
	var secErr *security.MailSecurityError
	if errors.As(err, &secErr) {
		return wireclient.JSONResponse(secErr.HTTPStatus, map[string]string{
			"code":  secErr.Code,
			"error": secErr.Detail,
		})
	}
	if errors.Is(err, storage.ErrUnderLegalHold) {
		return wireclient.JSONResponse(http.StatusConflict, map[string]string{
			"code":  security.ErrCodeMailUnderLegalHold,
			"error": "message is protected by an active legal hold",
		})
	}
	return wireclient.JSONResponse(http.StatusInternalServerError, map[string]string{
		"code":  "INTERNAL_ERROR",
		"error": err.Error(),
	})
}

func effectiveOrgID(p extsdk.Principal) string {
	if s := strings.TrimSpace(p.OrgID); s != "" {
		return s
	}
	if v, ok := p.Attr("org_id"); ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func isAdminPrincipal(p extsdk.Principal) bool {
	r := strings.ToLower(strings.TrimSpace(p.Role))
	return r == "owner" || r == "admin"
}

func canPublishToSharedSpace(p extsdk.Principal, targetSpaceID string) bool {
	if _, isPub := security.IsPublicChannelPrincipal(p); isPub {
		return false
	}
	targetSpaceID = strings.TrimSpace(targetSpaceID)
	if targetSpaceID == "" {
		return false
	}
	if isAdminPrincipal(p) {
		return true
	}
	if sr := strings.ToLower(strings.TrimSpace(p.SpaceRoles[targetSpaceID])); sr == "write" || sr == "admin" || sr == "owner" {
		return true
	}
	return false
}

// precheckExclusionBeforeCAS buffers only the RFC 5322 header block (up to 64 KiB) to evaluate
// tenant sensitive exclusions BEFORE streaming MIME/attachments to CAS (0-byte drop_before_ingest).
func precheckExclusionBeforeCAS(r io.Reader, engine *security.ExclusionEngine) (io.Reader, security.ExclusionOutcome) {
	if engine == nil {
		return r, security.ExclusionOutcome{Action: security.ExclusionAllow}
	}
	const maxHeaderPeekBytes = 64 * 1024
	br := bufio.NewReaderSize(r, 8192)
	var peek bytes.Buffer
	for peek.Len() < maxHeaderPeekBytes {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			peek.Write(line)
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 || err != nil {
			break
		}
	}
	replay := io.MultiReader(bytes.NewReader(peek.Bytes()), br)

	hdrBytes := peek.Bytes()
	if !bytes.HasSuffix(hdrBytes, []byte("\r\n\r\n")) && !bytes.HasSuffix(hdrBytes, []byte("\n\n")) {
		hdrBytes = append(append([]byte(nil), hdrBytes...), '\r', '\n', '\r', '\n')
	}
	tp := textproto.NewReader(bufio.NewReader(bytes.NewReader(hdrBytes)))
	mimeHdr, _ := tp.ReadMIMEHeader()
	if len(mimeHdr) == 0 {
		return replay, security.ExclusionOutcome{Action: security.ExclusionAllow}
	}

	var addrs []string
	for _, hKey := range []string{"From", "To", "Cc"} {
		for _, rawVal := range mimeHdr.Values(hKey) {
			decoded := mailmime.DecodeHeader(rawVal)
			if list, err := mail.ParseAddressList(decoded); err == nil {
				for _, a := range list {
					if strings.TrimSpace(a.Address) != "" {
						addrs = append(addrs, strings.ToLower(strings.TrimSpace(a.Address)))
					}
				}
			} else if strings.TrimSpace(decoded) != "" {
				addrs = append(addrs, strings.ToLower(strings.TrimSpace(decoded)))
			}
		}
	}
	subject := mailmime.DecodeHeader(mimeHdr.Get("Subject"))
	headersMap := make(map[string][]string, len(mimeHdr))
	for k, vals := range mimeHdr {
		decVals := make([]string, 0, len(vals))
		for _, v := range vals {
			decVals = append(decVals, mailmime.DecodeHeader(v))
		}
		headersMap[k] = decVals
	}
	outcome := engine.Evaluate(security.ExclusionEnvelope{
		Addresses: addrs,
		Subject:   subject,
		Headers:   headersMap,
	})
	return replay, outcome
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func containsStr(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

func newRandHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func truncateRunes(s string, max int) string {
	rs := []rune(strings.TrimSpace(s))
	if len(rs) <= max {
		return string(rs)
	}
	return string(rs[:max]) + "…"
}

func htmlEscapeMinimal(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

func scrubSecrets(msg string, secrets ...string) string {
	return security.ScrubSecrets(msg, secrets)
}

func (p *Plugin) wrapDialer(cfg Config) func(ctx context.Context) (wireclient.Transport, error) {
	return func(ctx context.Context) (wireclient.Transport, error) {
		var (
			tr  wireclient.Transport
			err error
		)
		if cfg.Dialer != nil {
			tr, err = cfg.Dialer(ctx)
		} else {
			switch cfg.Transport {
			case string(extsdk.TransportUnixSocket):
				tr, err = wireclient.DialUDS(ctx, cfg.SocketPath, wireclient.DefaultMaxFrameBytes, wireclient.DefaultReadTimeout)
			case string(extsdk.TransportStreamableHTTP):
				tr, err = wireclient.DialHTTPStream(ctx, cfg.Endpoint, cfg.Token, wireclient.DefaultMaxFrameBytes)
			default:
				tr, err = wireclient.DialWS(ctx, cfg.Endpoint, cfg.Token, wireclient.DefaultMaxFrameBytes)
			}
		}
		if err != nil {
			return nil, err
		}
		return &transparentHTTPTransport{Transport: tr}, nil
	}
}

type transparentHTTPTransport struct {
	wireclient.Transport
}

func (t *transparentHTTPTransport) WriteFrame(ctx context.Context, payload []byte) error {
	return t.Transport.WriteFrame(ctx, rewriteTransparentHTTPFrame(payload))
}

func rewriteTransparentHTTPFrame(payload []byte) []byte {
	if !strings.Contains(string(payload), internalTransparentHeader) {
		return payload
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil {
		return payload
	}
	resRaw, ok := frame["result"]
	if !ok || len(resRaw) == 0 {
		return payload
	}
	var res struct {
		StatusCode int               `json:"status_code"`
		Headers    map[string]string `json:"headers,omitempty"`
		Body       json.RawMessage   `json:"body,omitempty"`
	}
	if err := json.Unmarshal(resRaw, &res); err != nil {
		return payload
	}
	mode := res.Headers[internalTransparentHeader]
	if mode != "text" && mode != "base64" {
		return payload
	}
	var strVal string
	if err := json.Unmarshal(res.Body, &strVal); err != nil {
		return payload
	}
	hdrs := make(map[string]string, len(res.Headers))
	for k, v := range res.Headers {
		if k == internalTransparentHeader {
			continue
		}
		hdrs[k] = v
	}
	outRes := struct {
		StatusCode int               `json:"status_code"`
		Headers    map[string]string `json:"headers,omitempty"`
		BodyBase64 string            `json:"body_base64,omitempty"`
		BodyText   string            `json:"body_text,omitempty"`
	}{
		StatusCode: res.StatusCode,
		Headers:    hdrs,
	}
	if mode == "base64" {
		outRes.BodyBase64 = strVal
	} else {
		outRes.BodyText = strVal
	}
	newRes, err := json.Marshal(outRes)
	if err != nil {
		return payload
	}
	frame["result"] = newRes
	out, err := json.Marshal(frame)
	if err != nil {
		return payload
	}
	return out
}

func transparentTextResponse(status int, contentType, text string, extraHeaders map[string]string) wireclient.HTTPInvokeResult {
	hdrs := map[string]string{
		"Content-Type":            contentType,
		internalTransparentHeader: "text",
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	encoded, _ := json.Marshal(text)
	return wireclient.HTTPInvokeResult{
		StatusCode: status,
		Headers:    hdrs,
		Body:       encoded,
	}
}

func transparentBytesResponse(status int, contentType string, data []byte, extraHeaders map[string]string) wireclient.HTTPInvokeResult {
	hdrs := map[string]string{
		"Content-Type":            contentType,
		internalTransparentHeader: "base64",
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	encoded, _ := json.Marshal(base64.StdEncoding.EncodeToString(data))
	return wireclient.HTTPInvokeResult{
		StatusCode: status,
		Headers:    hdrs,
		Body:       encoded,
	}
}

func defaultLocalCASDir() string {
	if d := strings.TrimSpace(os.Getenv("FDBASE_MAIL_CAS_DIR")); d != "" {
		return d
	}
	if d := strings.TrimSpace(os.Getenv("FDBASE_PLUGIN_DATA_DIR")); d != "" {
		return filepath.Join(d, "cas")
	}
	return ""
}
