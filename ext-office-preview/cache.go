package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultCacheMaxBytes int64 = 1024 * 1024 * 1024 // 1 GiB
)

var reValidCacheKey = regexp.MustCompile(`^[0-9a-z_-]{8,128}$`)

// CacheStats captures disk cache occupancy and hit/miss counters.
type CacheStats struct {
	Dir        string `json:"dir"`
	Entries    int    `json:"entries"`
	TotalBytes int64  `json:"total_bytes"`
	MaxBytes   int64  `json:"max_bytes"`
	Hits       int64  `json:"hits"`
	Misses     int64  `json:"misses"`
	Evictions  int64  `json:"evictions"`
}

type cacheEntry struct {
	key        string
	path       string
	size       int64
	lastAccess int64 // unix nanos for deterministic LRU ordering
}

// PreviewCache is a concurrency-safe, SHA-256 content-addressed disk cache
// with bounded capacity LRU eviction and atomic file writes.
type PreviewCache struct {
	dir      string
	maxBytes int64

	mu         sync.Mutex
	entries    map[string]*cacheEntry
	totalBytes int64
	hits       int64
	misses     int64
	evictions  int64
	clockSeq   int64
}

// NewPreviewCache initializes a content-addressed PDF cache rooted at dir.
// Existing cached PDFs are indexed on startup and stale temp files are pruned.
func NewPreviewCache(dir string, maxBytes int64) (*PreviewCache, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("cache directory is required")
	}
	if maxBytes <= 0 {
		maxBytes = defaultCacheMaxBytes
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create cache dir %q: %w", dir, err)
	}
	c := &PreviewCache{
		dir:      dir,
		maxBytes: maxBytes,
		entries:  make(map[string]*cacheEntry),
	}
	if err := c.scanExisting(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *PreviewCache) scanExisting() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	err := filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(path)
			return nil
		}
		if !strings.HasSuffix(name, ".pdf") {
			return nil
		}
		key := strings.TrimSuffix(name, ".pdf")
		if !reValidCacheKey.MatchString(key) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() <= 0 {
			_ = os.Remove(path)
			return nil
		}
		c.entries[key] = &cacheEntry{
			key:        key,
			path:       path,
			size:       info.Size(),
			lastAccess: info.ModTime().UnixNano(),
		}
		c.totalBytes += info.Size()
		return nil
	})
	if err != nil {
		return fmt.Errorf("scan preview cache: %w", err)
	}
	c.evictLocked()
	return nil
}

func (c *PreviewCache) nextAccessLocked() int64 {
	now := time.Now().UnixNano()
	if now <= c.clockSeq {
		c.clockSeq++
		return c.clockSeq
	}
	c.clockSeq = now
	return now
}

func (c *PreviewCache) entryPath(key string) (string, error) {
	if !reValidCacheKey.MatchString(key) {
		return "", fmt.Errorf("invalid cache key %q", key)
	}
	shard := key[:2]
	return filepath.Join(c.dir, shard, key+".pdf"), nil
}

// Open returns an open read-only handle and byte size if key exists in cache.
// Opening inside the cache mutex prevents TOCTOU races against LRU eviction.
func (c *PreviewCache) Open(key string) (*os.File, int64, bool) {
	if !reValidCacheKey.MatchString(key) {
		return nil, 0, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	ent, ok := c.entries[key]
	if !ok {
		c.misses++
		return nil, 0, false
	}

	f, err := os.Open(ent.path)
	if err != nil {
		c.totalBytes -= ent.size
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
		delete(c.entries, key)
		c.misses++
		return nil, 0, false
	}

	info, err := f.Stat()
	if err != nil || info.Size() <= 0 {
		_ = f.Close()
		_ = os.Remove(ent.path)
		c.totalBytes -= ent.size
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
		delete(c.entries, key)
		c.misses++
		return nil, 0, false
	}

	ent.lastAccess = c.nextAccessLocked()
	now := time.Now()
	_ = os.Chtimes(ent.path, now, now)
	c.hits++
	return f, info.Size(), true
}

// PutFile atomically stores the PDF located at srcPath under key and enforces
// the maximum capacity via LRU eviction. If the file exceeds maxBytes, it is
// not stored in the cache (returns false, nil).
func (c *PreviewCache) PutFile(key, srcPath string) (bool, error) {
	dstPath, err := c.entryPath(key)
	if err != nil {
		return false, err
	}

	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		return false, fmt.Errorf("stat source pdf: %w", err)
	}
	if srcInfo.Size() <= 0 {
		return false, errors.New("refusing to cache empty PDF")
	}
	if srcInfo.Size() > c.maxBytes {
		return false, nil
	}

	shardDir := filepath.Dir(dstPath)
	if err := os.MkdirAll(shardDir, 0o750); err != nil {
		return false, fmt.Errorf("create cache shard dir: %w", err)
	}

	tmpFile, err := os.CreateTemp(shardDir, key+".*.tmp")
	if err != nil {
		return false, fmt.Errorf("create cache temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	srcFile, err := os.Open(srcPath)
	if err != nil {
		_ = tmpFile.Close()
		return false, fmt.Errorf("open source pdf: %w", err)
	}
	written, copyErr := io.Copy(tmpFile, srcFile)
	_ = srcFile.Close()
	closeErr := tmpFile.Close()
	if copyErr != nil {
		return false, fmt.Errorf("write cache temp file: %w", copyErr)
	}
	if closeErr != nil {
		return false, fmt.Errorf("close cache temp file: %w", closeErr)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := os.Rename(tmpPath, dstPath); err != nil {
		return false, fmt.Errorf("commit cache entry: %w", err)
	}
	cleanupTmp = false

	if prev, exists := c.entries[key]; exists {
		c.totalBytes -= prev.size
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
	}
	c.entries[key] = &cacheEntry{
		key:        key,
		path:       dstPath,
		size:       written,
		lastAccess: c.nextAccessLocked(),
	}
	c.totalBytes += written
	c.evictLocked()
	return true, nil
}

func (c *PreviewCache) evictLocked() {
	if c.totalBytes <= c.maxBytes || len(c.entries) == 0 {
		return
	}
	ordered := make([]*cacheEntry, 0, len(c.entries))
	for _, ent := range c.entries {
		ordered = append(ordered, ent)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].lastAccess == ordered[j].lastAccess {
			return ordered[i].key < ordered[j].key
		}
		return ordered[i].lastAccess < ordered[j].lastAccess
	})

	for _, ent := range ordered {
		if c.totalBytes <= c.maxBytes {
			break
		}
		_ = os.Remove(ent.path)
		delete(c.entries, ent.key)
		c.totalBytes -= ent.size
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
		c.evictions++
	}
}

// Stats returns a snapshot of current cache metrics.
func (c *PreviewCache) Stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{
		Dir:        c.dir,
		Entries:    len(c.entries),
		TotalBytes: c.totalBytes,
		MaxBytes:   c.maxBytes,
		Hits:       c.hits,
		Misses:     c.misses,
		Evictions:  c.evictions,
	}
}

// makeCacheKey creates a deterministic, safe content-addressed cache key binding
// the source document SHA-256 and rendering mode (singlePage flag).
func makeCacheKey(sha256Hex string, singlePage bool) string {
	if singlePage {
		return sha256Hex + "_sp1"
	}
	return sha256Hex + "_sp0"
}

// singleflightGroup deduplicates concurrent work for identical cache keys using
// only Go standard library primitives (no extra module dependencies).
type sfCall struct {
	wg  sync.WaitGroup
	val any
	err error
}

type singleflightGroup struct {
	mu sync.Mutex
	m  map[string]*sfCall
}

func (g *singleflightGroup) Do(key string, fn func() (any, error)) (v any, err error, shared bool) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*sfCall)
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err, true
	}
	c := new(sfCall)
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			c.err = fmt.Errorf("singleflight panic: %v", r)
		}
		c.wg.Done()
		g.mu.Lock()
		delete(g.m, key)
		g.mu.Unlock()
	}()

	c.val, c.err = fn()
	return c.val, c.err, false
}
