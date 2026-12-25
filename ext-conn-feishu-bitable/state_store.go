package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	defaultIdemTTL        = 24 * time.Hour
	stateSnapshotVersion  = 1
	stateSnapshotFilename = "feishu-bitable-state.json"
)

type persistedIdemEntry struct {
	Response  extsdk.WritebackResponse `json:"response"`
	ExpiresAt time.Time                `json:"expires_at"`
}

type connectorStateSnapshot struct {
	Version         int                             `json:"version"`
	UpdatedAt       time.Time                       `json:"updated_at"`
	AntiLoopEntries map[string]time.Time            `json:"anti_loop_entries,omitempty"`
	IdemCache       map[string]persistedIdemEntry   `json:"idem_cache,omitempty"`
	RecordIdemCache map[string]committedWriteRecord `json:"record_idem_cache,omitempty"`
}

// stateStore provides lightweight atomic JSON snapshot persistence (temp file + os.Rename)
// for anti-loop suppression and writeback idempotency caches across sidecar restarts.
type stateStore struct {
	dir  string
	path string
	mu   sync.Mutex
}

func newStateStore(dir string) (*stateStore, error) {
	clean := strings.TrimSpace(dir)
	if clean == "" {
		return nil, nil
	}
	if err := os.MkdirAll(clean, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir %q: %w", clean, err)
	}
	return &stateStore{
		dir:  clean,
		path: filepath.Join(clean, stateSnapshotFilename),
	}, nil
}

func (s *stateStore) Load() (*connectorStateSnapshot, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read state snapshot: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var snap connectorStateSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("decode state snapshot: %w", err)
	}
	return &snap, nil
}

func (s *stateStore) Save(snap connectorStateSnapshot) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	snap.Version = stateSnapshotVersion
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state snapshot: %w", err)
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(s.dir, ".feishu-bitable-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state snapshot: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state snapshot: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state snapshot: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state snapshot: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("rename temp state snapshot: %w", err)
	}
	cleanup = false
	return nil
}

func (c *Connector) effectiveIdemTTL() time.Duration {
	if c.cfg.IdemTTL > 0 {
		return c.cfg.IdemTTL
	}
	return defaultIdemTTL
}

func (c *Connector) loadPersistedState() {
	if c.stateStore == nil {
		return
	}
	snap, err := c.stateStore.Load()
	if err != nil {
		slog.Warn("feishu-bitable failed to load persisted state snapshot; starting fresh", "error", scrubSecrets(err.Error()))
		return
	}
	if snap == nil {
		return
	}

	now := c.now().UTC()
	pruned := false

	if len(snap.AntiLoopEntries) > 0 {
		if dropped := c.loopGuard.LoadEntries(snap.AntiLoopEntries, now); dropped > 0 {
			pruned = true
		}
	}

	c.idemMu.Lock()
	if c.idemCache == nil {
		c.idemCache = make(map[string]persistedIdemEntry)
	}
	for k, v := range snap.IdemCache {
		if strings.TrimSpace(k) == "" {
			pruned = true
			continue
		}
		if !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt) {
			pruned = true
			continue
		}
		if len(c.idemCache) >= maxIdempotencyCacheSize {
			break
		}
		if v.ExpiresAt.IsZero() {
			v.ExpiresAt = now.Add(c.effectiveIdemTTL())
		}
		c.idemCache[k] = v
	}

	if c.recordIdemCache == nil {
		c.recordIdemCache = make(map[string]committedWriteRecord)
	}
	for k, v := range snap.RecordIdemCache {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v.RecordID) == "" {
			pruned = true
			continue
		}
		if !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt) {
			pruned = true
			continue
		}
		if len(c.recordIdemCache) >= maxRecordIdempotencyCacheSize {
			break
		}
		if v.ExpiresAt.IsZero() {
			v.ExpiresAt = now.Add(c.effectiveIdemTTL())
		}
		c.recordIdemCache[k] = v
	}
	c.idemMu.Unlock()

	if pruned {
		c.persistState()
	}
}

func (c *Connector) persistState() {
	if c.stateStore == nil {
		return
	}
	now := c.now().UTC()
	antiLoopSnap := c.loopGuard.Snapshot(now)

	c.idemMu.Lock()
	idemSnap := make(map[string]persistedIdemEntry, len(c.idemCache))
	for k, v := range c.idemCache {
		if !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt) {
			delete(c.idemCache, k)
			continue
		}
		idemSnap[k] = v
	}
	recIdemSnap := make(map[string]committedWriteRecord, len(c.recordIdemCache))
	for k, v := range c.recordIdemCache {
		if !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt) {
			delete(c.recordIdemCache, k)
			continue
		}
		recIdemSnap[k] = v
	}
	c.idemMu.Unlock()

	snap := connectorStateSnapshot{
		Version:         stateSnapshotVersion,
		UpdatedAt:       now,
		AntiLoopEntries: antiLoopSnap,
		IdemCache:       idemSnap,
		RecordIdemCache: recIdemSnap,
	}
	if err := c.stateStore.Save(snap); err != nil {
		slog.Warn("feishu-bitable failed to persist state snapshot", "error", scrubSecrets(err.Error()))
	}
}
