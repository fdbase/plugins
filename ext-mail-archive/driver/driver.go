package driver

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

// TransientCreds holds short-lived credentials injected strictly in memory from L1 Vault.
// Must NEVER be persisted to disk or logged.
type TransientCreds struct {
	Username     string
	Password     string
	AccessToken  string
	RefreshToken string
	ClientID     string
	ClientSecret string
	TenantID     string
	AuthMode     string // "password" | "xoauth2" | "oauth2_client_credentials" | "oauth2_refresh_token"
}

// ProbeResult describes a mailbox server's negotiated capabilities and health.
type ProbeResult struct {
	OK           bool     `json:"ok"`
	Capabilities []string `json:"capabilities,omitempty"`
	HasCONDSTORE bool     `json:"has_condstore"`
	HasQRESYNC   bool     `json:"has_qresync"`
	HasID        bool     `json:"has_id"`
	HasSpecial   bool     `json:"has_special_use"`
	Message      string   `json:"message,omitempty"`
}

// RemoteFolder represents an auto-discovered mailbox folder normalized to FDBase roles.
type RemoteFolder struct {
	RemoteName  string   `json:"remote_name"`
	DisplayName string   `json:"display_name"`
	Delimiter   string   `json:"delimiter"`
	SpecialUse  string   `json:"special_use"` // inbox|sent|archive|drafts|trash|junk|journal|custom
	SyncPolicy  string   `json:"sync_policy"` // sync|skip|compliance_only
	Attributes  []string `json:"attributes,omitempty"`
}

// RawMessageEnvelope carries transport metadata alongside a streaming RFC 5322 io.Reader.
type RawMessageEnvelope struct {
	RemoteFolderID     string
	RemoteUID          uint64
	RemoteMsgID        string
	RemoteThreadID     string
	InternalDate       time.Time
	SizeBytes          int64
	Flags              []string
	EnvelopeSender     string
	EnvelopeRecipients []string
	IsJournalWrapper   bool
}

// SyncWindowRequest specifies an incremental, hot-window, or chained cold-backfill slice.
type SyncWindowRequest struct {
	Account       storage.MailAccount
	Folder        storage.MailFolder
	Mode          string // "incremental" | "hot_window" | "cold_slice" | "reconcile"
	HotSince      time.Time
	SliceMinUID   uint64
	SliceMaxUID   uint64
	MaxMessages   int
	MaxBatchBytes int64
	// KnownMessageIDLookup lets UIDVALIDITY reconciliation avoid downloading bodies for existing messages.
	KnownMessageIDLookup func(ctx context.Context, rfcMsgID string) (existingMsgID string, ok bool)
}

// ReconciledUID records a zero-body UID re-mapping after UIDVALIDITY reset.
type ReconciledUID struct {
	MessageID string
	NewUID    uint64
}

// SyncWindowResult reports updated cursors and pagination watermarks for PG17 persistence.
type SyncWindowResult struct {
	UIDValidity       int64
	LastUID           int64
	HighestModSeq     int64
	BackfillOldestUID int64
	BackfillDone      bool
	DeltaLink         string
	HistoryID         int64
	FetchedCount      int
	ReconciledUIDs    []ReconciledUID
	RateLimited       bool
	RetryAfter        time.Duration
}

// MailSourceDriver is the unified streaming collector interface covering 99% of enterprise mailboxes.
type MailSourceDriver interface {
	Name() string
	Probe(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) (*ProbeResult, error)
	DiscoverFolders(ctx context.Context, acc storage.MailAccount, creds *TransientCreds) ([]RemoteFolder, error)
	SyncWindow(
		ctx context.Context,
		req SyncWindowRequest,
		creds *TransientCreds,
		onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	) (*SyncWindowResult, error)
}

// ProviderProfile encodes rate limits and protocol quirks for major Chinese & global enterprise mail providers.
type ProviderProfile struct {
	Preset             string
	DefaultIMAPHost    string
	DefaultIMAPPort    int
	SendIDBeforeSelect bool // Required by NetEase 163/126/qiye to avoid "NO SELECT Unsafe Login"
	MaxConnPerAccount  int
	MaxConnPerDomain   int
	MaxFetchBatch      int
	MaxBatchBytes      int64
	ColdSliceUIDs      uint64
	BaseBackoff        time.Duration
	MaxBackoff         time.Duration
}

// LookupProviderProfile returns tuned concurrency/quirk settings for domestic & global enterprise mail providers.
func LookupProviderProfile(preset string) ProviderProfile {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "tencent_exmail", "qq", "exmail":
		return ProviderProfile{
			Preset:            "tencent_exmail",
			DefaultIMAPHost:   "imap.exmail.qq.com",
			DefaultIMAPPort:   993,
			MaxConnPerAccount: 2, // 1 realtime + 1 low-priority backfill
			MaxConnPerDomain:  12,
			MaxFetchBatch:     20,
			MaxBatchBytes:     16 << 20,
			ColdSliceUIDs:     500,
			BaseBackoff:       30 * time.Second,
			MaxBackoff:        15 * time.Minute,
		}
	case "alimail", "aliyun":
		return ProviderProfile{
			Preset:            "alimail",
			DefaultIMAPHost:   "imap.qiye.aliyun.com",
			DefaultIMAPPort:   993,
			MaxConnPerAccount: 2,
			MaxConnPerDomain:  16,
			MaxFetchBatch:     25,
			MaxBatchBytes:     16 << 20,
			ColdSliceUIDs:     500, // Never run unbounded SEARCH ALL on huge Alimail folders
			BaseBackoff:       20 * time.Second,
			MaxBackoff:        10 * time.Minute,
		}
	case "netease", "163", "126", "qiye163":
		return ProviderProfile{
			Preset:             "netease",
			DefaultIMAPHost:    "imaphz.qiye.163.com",
			DefaultIMAPPort:    993,
			SendIDBeforeSelect: true, // RFC 2971 ID mandatory before SELECT
			MaxConnPerAccount:  2,
			MaxConnPerDomain:   12,
			MaxFetchBatch:      20,
			MaxBatchBytes:      16 << 20,
			ColdSliceUIDs:      500,
			BaseBackoff:        30 * time.Second,
			MaxBackoff:         15 * time.Minute,
		}
	case "263", "coremail":
		return ProviderProfile{
			Preset:            strings.ToLower(strings.TrimSpace(preset)),
			DefaultIMAPHost:   "imap.263.net",
			DefaultIMAPPort:   993,
			MaxConnPerAccount: 2,
			MaxConnPerDomain:  16,
			MaxFetchBatch:     20,
			MaxBatchBytes:     16 << 20,
			ColdSliceUIDs:     500,
			BaseBackoff:       20 * time.Second,
			MaxBackoff:        10 * time.Minute,
		}
	default:
		return ProviderProfile{
			Preset:            "generic",
			DefaultIMAPPort:   993,
			MaxConnPerAccount: 2,
			MaxConnPerDomain:  24,
			MaxFetchBatch:     50,
			MaxBatchBytes:     32 << 20,
			ColdSliceUIDs:     500,
			BaseBackoff:       10 * time.Second,
			MaxBackoff:        10 * time.Minute,
		}
	}
}

// DomainLimiter enforces per-domain and per-account concurrency ceilings to prevent mail-server IP bans.
type DomainLimiter struct {
	mu      sync.Mutex
	buckets map[string]chan struct{}
}

// NewDomainLimiter creates an empty multi-bucket semaphore limiter.
func NewDomainLimiter() *DomainLimiter {
	return &DomainLimiter{buckets: make(map[string]chan struct{})}
}

// Acquire reserves a concurrency slot for key (up to limit) and returns a release closure.
func (l *DomainLimiter) Acquire(ctx context.Context, key string, limit int) (func(), error) {
	if limit <= 0 {
		limit = 2
	}
	l.mu.Lock()
	ch, ok := l.buckets[key]
	if !ok {
		ch = make(chan struct{}, limit)
		l.buckets[key] = ch
	}
	l.mu.Unlock()

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// DialerOptions allows injecting custom TLS / net.DialContext (e.g., safeDialContext or in-memory test pipes).
type DialerOptions struct {
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	TLSConfig   *tls.Config
	UsePlainTCP bool // Test-only seam for mock loopback IMAP servers
}
