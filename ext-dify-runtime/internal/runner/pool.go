// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package runner

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultMaxWarmPlugins = 8
	DefaultIdleTTL        = 180 * time.Second
	DefaultMaxConcurrency = 16
	DefaultInvokeTimeout  = 60 * time.Second
)

var (
	ErrPluginNotRegistered = errors.New("runner: plugin not registered in pool")
	ErrPoolClosed          = errors.New("runner: process pool closed")
)

// PoolConfig configures the LRU idle-hibernating Python subprocess pool.
type PoolConfig struct {
	MaxWarmPlugins int
	IdleTTL        time.Duration
	ReapInterval   time.Duration
	MaxConcurrency int
	InvokeTimeout  time.Duration
	Proxy          ProxyConfig
	Backcall       BackcallHandler
	Logger         *slog.Logger
}

// PoolStats reports runtime metrics for observability and health checks.
type PoolStats struct {
	RegisteredPlugins int
	WarmProcesses     int
	HibernatedTotal   int64
	EvictedTotal      int64
	InvocationsTotal  int64
}

type warmEntry struct {
	pluginID string
	proc     *Process
	elem     *list.Element
}

// Pool manages resident Python plugin subprocesses with LRU eviction,
// automatic idle hibernation (default 180s), and global concurrency limiting.
type Pool struct {
	cfg      PoolConfig
	mu       sync.Mutex
	specs    map[string]PluginRuntimeSpec
	warm     map[string]*warmEntry
	lru      *list.List // front = most recently used, back = least recently used
	starting map[string]chan struct{}
	slotCh   chan struct{}
	sem      chan struct{}
	stopCh   chan struct{}
	stopOnce sync.Once
	reaperWG sync.WaitGroup
	closed   atomic.Bool

	hibernatedTotal  atomic.Int64
	evictedTotal     atomic.Int64
	invocationsTotal atomic.Int64
	sessionSeq       atomic.Uint64
}

// NewPool creates and starts the background idle-reaping LRU process pool.
func NewPool(cfg PoolConfig) *Pool {
	if cfg.MaxWarmPlugins <= 0 {
		cfg.MaxWarmPlugins = DefaultMaxWarmPlugins
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = DefaultIdleTTL
	}
	if cfg.ReapInterval <= 0 {
		cfg.ReapInterval = cfg.IdleTTL / 3
		if cfg.ReapInterval > 15*time.Second {
			cfg.ReapInterval = 15 * time.Second
		}
		if cfg.ReapInterval < 20*time.Millisecond {
			cfg.ReapInterval = 20 * time.Millisecond
		}
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = DefaultMaxConcurrency
	}
	if cfg.InvokeTimeout <= 0 {
		cfg.InvokeTimeout = DefaultInvokeTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	p := &Pool{
		cfg:      cfg,
		specs:    make(map[string]PluginRuntimeSpec),
		warm:     make(map[string]*warmEntry),
		lru:      list.New(),
		starting: make(map[string]chan struct{}),
		slotCh:   make(chan struct{}),
		sem:      make(chan struct{}, cfg.MaxConcurrency),
		stopCh:   make(chan struct{}),
	}

	p.reaperWG.Add(1)
	go p.reapLoop()
	return p
}

// RegisterPlugin registers or replaces a plugin runtime specification.
func (p *Pool) RegisterPlugin(spec PluginRuntimeSpec) error {
	if spec.PluginID == "" {
		return errors.New("runner: plugin_id is required")
	}
	if err := ValidateSafeWorkingDir(spec.WorkDir); err != nil {
		return err
	}
	if spec.Proxy == (ProxyConfig{}) {
		spec.Proxy = p.cfg.Proxy
	}
	if err := ValidateProxyConfig(spec.Proxy); err != nil {
		return err
	}
	if spec.Backcall == nil {
		spec.Backcall = p.cfg.Backcall
	}
	if spec.Logger == nil {
		spec.Logger = p.cfg.Logger
	}

	p.mu.Lock()
	p.specs[spec.PluginID] = spec
	p.mu.Unlock()
	return nil
}

// Invoke acquires a concurrency slot, wakes or reuses the plugin's Python subprocess,
// executes the NDJSON session, and refreshes LRU recency.
func (p *Pool) Invoke(ctx context.Context, pluginID string, req InvocationRequest) (*InvocationResult, error) {
	if p.closed.Load() {
		return nil, ErrPoolClosed
	}

	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	invokeCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		invokeCtx, cancel = context.WithTimeout(ctx, p.cfg.InvokeTimeout)
		defer cancel()
	}

	proc, err := p.acquireProcess(invokeCtx, pluginID)
	if err != nil {
		return nil, err
	}
	defer func() {
		proc.release()
		p.notifySlotWaiters()
	}()

	if req.SessionID == "" {
		seq := p.sessionSeq.Add(1)
		req.SessionID = fmt.Sprintf("sess-%d-%d", time.Now().UnixNano(), seq)
	}
	p.invocationsTotal.Add(1)

	res, err := proc.Invoke(invokeCtx, req)
	if err != nil {
		if !proc.Alive() {
			p.removeDeadProcess(pluginID, proc)
		}
		return nil, err
	}
	p.touchLRU(pluginID, proc)
	return res, nil
}

// Stats returns current warm process and hibernation counts.
func (p *Pool) Stats() PoolStats {
	p.mu.Lock()
	reg := len(p.specs)
	warm := len(p.warm)
	p.mu.Unlock()
	return PoolStats{
		RegisteredPlugins: reg,
		WarmProcesses:     warm,
		HibernatedTotal:   p.hibernatedTotal.Load(),
		EvictedTotal:      p.evictedTotal.Load(),
		InvocationsTotal:  p.invocationsTotal.Load(),
	}
}

// ReapIdle immediately checks and hibernates any warm process idle >= IdleTTL.
func (p *Pool) ReapIdle(now time.Time) int {
	var toClose []*Process

	p.mu.Lock()
	for id, entry := range p.warm {
		if !entry.proc.Alive() {
			p.lru.Remove(entry.elem)
			delete(p.warm, id)
			continue
		}
		if entry.proc.InFlight() == 0 && now.Sub(entry.proc.LastUsed()) >= p.cfg.IdleTTL {
			p.lru.Remove(entry.elem)
			delete(p.warm, id)
			toClose = append(toClose, entry.proc)
		}
	}
	if len(toClose) > 0 {
		p.notifySlotWaitersLocked()
	}
	p.mu.Unlock()

	for _, proc := range toClose {
		_ = proc.Close()
		p.hibernatedTotal.Add(1)
	}
	return len(toClose)
}

// Close stops the reaper and terminates every running Python subprocess cleanly.
func (p *Pool) Close() error {
	p.closed.Store(true)
	p.stopOnce.Do(func() { close(p.stopCh) })
	p.reaperWG.Wait()

	p.mu.Lock()
	procs := make([]*Process, 0, len(p.warm))
	for id, entry := range p.warm {
		procs = append(procs, entry.proc)
		delete(p.warm, id)
	}
	p.lru.Init()
	p.notifySlotWaitersLocked()
	p.mu.Unlock()

	var wg sync.WaitGroup
	for _, proc := range procs {
		wg.Add(1)
		go func(pr *Process) {
			defer wg.Done()
			_ = pr.Close()
		}(proc)
	}
	wg.Wait()
	return nil
}

func (p *Pool) acquireProcess(ctx context.Context, pluginID string) (*Process, error) {
	for {
		if p.closed.Load() {
			return nil, ErrPoolClosed
		}

		p.mu.Lock()
		spec, ok := p.specs[pluginID]
		if !ok {
			p.mu.Unlock()
			return nil, fmt.Errorf("%w: %q", ErrPluginNotRegistered, pluginID)
		}
		if entry, exists := p.warm[pluginID]; exists {
			if entry.proc.reserve() {
				p.lru.MoveToFront(entry.elem)
				proc := entry.proc
				p.mu.Unlock()
				return proc, nil
			}
			p.lru.Remove(entry.elem)
			delete(p.warm, pluginID)
			p.notifySlotWaitersLocked()
		}
		if waitCh, inProg := p.starting[pluginID]; inProg {
			p.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		// Strictly enforce len(warm) + len(starting) <= MaxWarmPlugins ceiling.
		// If at capacity, evict an LRU idle process; if all warm processes are busy or
		// slots are occupied by concurrent startups, wait until a slot becomes available.
		var evicted *Process
		if len(p.warm)+len(p.starting) >= p.cfg.MaxWarmPlugins {
			evicted = p.evictLRUIdleLocked()
			if evicted == nil {
				waitSlot := p.slotCh
				p.mu.Unlock()
				select {
				case <-waitSlot:
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}

		waitCh := make(chan struct{})
		p.starting[pluginID] = waitCh
		p.mu.Unlock()

		if evicted != nil {
			_ = evicted.Close()
			p.evictedTotal.Add(1)
		}

		proc, err := StartProcess(ctx, spec)

		p.mu.Lock()
		delete(p.starting, pluginID)
		reserved := false
		if err == nil && !p.closed.Load() {
			if proc.reserve() {
				reserved = true
				entry := &warmEntry{pluginID: pluginID, proc: proc}
				entry.elem = p.lru.PushFront(entry)
				p.warm[pluginID] = entry
			}
		}
		close(waitCh)
		p.notifySlotWaitersLocked()
		p.mu.Unlock()

		if err != nil {
			return nil, err
		}
		if p.closed.Load() {
			if reserved {
				proc.release()
			}
			_ = proc.Close()
			return nil, ErrPoolClosed
		}
		if !reserved {
			return nil, ErrProcessClosed
		}
		return proc, nil
	}
}

func (p *Pool) evictLRUIdleLocked() *Process {
	for elem := p.lru.Back(); elem != nil; elem = elem.Prev() {
		entry := elem.Value.(*warmEntry)
		if entry.proc.InFlight() == 0 {
			p.lru.Remove(elem)
			delete(p.warm, entry.pluginID)
			return entry.proc
		}
	}
	return nil
}

func (p *Pool) touchLRU(pluginID string, proc *Process) {
	p.mu.Lock()
	if entry, ok := p.warm[pluginID]; ok && entry.proc == proc {
		p.lru.MoveToFront(entry.elem)
	}
	p.mu.Unlock()
}

func (p *Pool) removeDeadProcess(pluginID string, proc *Process) {
	p.mu.Lock()
	if entry, ok := p.warm[pluginID]; ok && entry.proc == proc {
		p.lru.Remove(entry.elem)
		delete(p.warm, pluginID)
	}
	p.notifySlotWaitersLocked()
	p.mu.Unlock()
}

func (p *Pool) notifySlotWaiters() {
	p.mu.Lock()
	p.notifySlotWaitersLocked()
	p.mu.Unlock()
}

func (p *Pool) notifySlotWaitersLocked() {
	close(p.slotCh)
	p.slotCh = make(chan struct{})
}

func (p *Pool) reapLoop() {
	defer p.reaperWG.Done()
	ticker := time.NewTicker(p.cfg.ReapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case now := <-ticker.C:
			p.ReapIdle(now)
		}
	}
}
