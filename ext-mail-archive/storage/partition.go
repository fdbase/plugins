package storage

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"
)

const (
	// PartitionTablePrefix is the naming prefix for monthly mail_messages partitions.
	PartitionTablePrefix = "mail_messages_"
	// DefaultFuturePrecreateMonths is how many future months are pre-created at startup/maintenance.
	DefaultFuturePrecreateMonths = 3
)

// PartitionRange describes a single monthly RANGE partition boundary [From, To).
type PartitionRange struct {
	Name string
	From time.Time
	To   time.Time
}

// PartitionDDL returns the idempotent PostgreSQL 17 DDL for this monthly partition.
func (p PartitionRange) PartitionDDL() string {
	return fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s PARTITION OF mail_messages FOR VALUES FROM ('%s') TO ('%s')`,
		p.Name,
		p.From.UTC().Format("2006-01-02 15:04:05+00"),
		p.To.UTC().Format("2006-01-02 15:04:05+00"),
	)
}

// AdvisoryLockKey returns a deterministic int64 advisory lock key for concurrent partition creation.
func (p PartitionRange) AdvisoryLockKey() int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("app_ext_mail_archive:" + p.Name))
	return int64(h.Sum64())
}

// PartitionForTime computes the UTC monthly partition metadata for ts.
// Dates outside [1970-01-01, 2100-01-01) return an error so extreme corrupt headers can be sanitized first.
func PartitionForTime(ts time.Time) (PartitionRange, error) {
	u := ts.UTC()
	if u.Year() < 1970 || u.Year() >= 2100 {
		return PartitionRange{}, fmt.Errorf("storage: sent_at year %d out of partitionable range [1970,2100)", u.Year())
	}
	from := time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	name := fmt.Sprintf("%s%04d_%02d", PartitionTablePrefix, from.Year(), int(from.Month()))
	return PartitionRange{Name: name, From: from, To: to}, nil
}

// PartitionExecutor runs partition creation DDL (either PG17 advisory-locked SQL or an in-memory tracker).
type PartitionExecutor interface {
	CreateMonthlyPartition(ctx context.Context, pr PartitionRange) error
}

// PartitionManager dynamically guarantees monthly partitions exist BEFORE any row is inserted,
// preventing historical backfill (e.g. 2021-2026) or year rollovers from ever landing in mail_messages_default.
type PartitionManager struct {
	exec PartitionExecutor

	mu      sync.RWMutex
	ensured map[string]PartitionRange
}

// NewPartitionManager constructs a PartitionManager backed by exec.
func NewPartitionManager(exec PartitionExecutor) *PartitionManager {
	return &PartitionManager{
		exec:    exec,
		ensured: make(map[string]PartitionRange),
	}
}

// EnsureMonth ensures the UTC monthly partition covering ts exists and returns its PartitionRange.
func (m *PartitionManager) EnsureMonth(ctx context.Context, ts time.Time) (PartitionRange, error) {
	if m == nil || m.exec == nil {
		return PartitionRange{}, errors.New("storage: partition manager executor is nil")
	}
	pr, err := PartitionForTime(ts)
	if err != nil {
		return PartitionRange{}, err
	}
	m.mu.RLock()
	if existing, ok := m.ensured[pr.Name]; ok {
		m.mu.RUnlock()
		return existing, nil
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.ensured[pr.Name]; ok {
		return existing, nil
	}
	if err := m.exec.CreateMonthlyPartition(ctx, pr); err != nil {
		return PartitionRange{}, err
	}
	m.ensured[pr.Name] = pr
	return pr, nil
}

// EnsureWindow pre-creates the current month plus `futureMonths` ahead (default 3).
func (m *PartitionManager) EnsureWindow(ctx context.Context, now time.Time, futureMonths int) ([]PartitionRange, error) {
	if futureMonths <= 0 {
		futureMonths = DefaultFuturePrecreateMonths
	}
	base := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	out := make([]PartitionRange, 0, futureMonths+1)
	for i := 0; i <= futureMonths; i++ {
		pr, err := m.EnsureMonth(ctx, base.AddDate(0, i, 0))
		if err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, nil
}

// EnsuredPartitions returns a snapshot of all monthly partition names created so far.
func (m *PartitionManager) EnsuredPartitions() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.ensured))
	for name := range m.ensured {
		out = append(out, name)
	}
	return out
}
