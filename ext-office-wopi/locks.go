package main

import (
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultLockTTL is the standard MS-WOPI 30-minute lock duration.
	DefaultLockTTL = 30 * time.Minute
	// MaxWOPILockLength enforces the MS-WOPI ExtendedLockLength (1024 ASCII bytes).
	MaxWOPILockLength = 1024
)

var (
	ErrInvalidLockID = errors.New("wopi lock id must be non-empty and <= 1024 bytes")
)

type lockEntry struct {
	lockID    string
	expiresAt time.Time
}

// LockOutcome describes the result of a WOPI lock state transition.
type LockOutcome struct {
	Conflict    bool
	CurrentLock string
	Reason      string
}

// LockManager implements a concurrency-safe in-memory MS-WOPI lock table with
// 30-minute lock expiration and atomic UNLOCK_AND_RELOCK support.
type LockManager struct {
	mu    sync.Mutex
	locks map[string]lockEntry
	ttl   time.Duration
	now   func() time.Time
}

func NewLockManager(ttl time.Duration, now func() time.Time) *LockManager {
	if ttl <= 0 {
		ttl = DefaultLockTTL
	}
	if now == nil {
		now = time.Now
	}
	return &LockManager{
		locks: make(map[string]lockEntry),
		ttl:   ttl,
		now:   now,
	}
}

func validateLockID(lockID string) error {
	if lockID == "" || len(lockID) > MaxWOPILockLength {
		return ErrInvalidLockID
	}
	return nil
}

func (m *LockManager) pruneExpiredLocked(now time.Time) {
	for id, entry := range m.locks {
		if !entry.expiresAt.After(now) {
			delete(m.locks, id)
		}
	}
}

func (m *LockManager) activeLockLocked(fileID string, now time.Time) (lockEntry, bool) {
	entry, ok := m.locks[fileID]
	if !ok {
		return lockEntry{}, false
	}
	if !entry.expiresAt.After(now) {
		delete(m.locks, fileID)
		return lockEntry{}, false
	}
	return entry, true
}

// Lock implements WOPI LOCK: acquires lock if unlocked/expired, refreshes TTL if same lockID,
// or returns Conflict with CurrentLock if held by another lockID.
func (m *LockManager) Lock(fileID, lockID string) (LockOutcome, error) {
	if err := validateLockID(lockID); err != nil {
		return LockOutcome{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	if cur, ok := m.activeLockLocked(fileID, now); ok {
		if cur.lockID != lockID {
			return LockOutcome{
				Conflict:    true,
				CurrentLock: cur.lockID,
				Reason:      "file is locked by another lock id",
			}, nil
		}
		m.locks[fileID] = lockEntry{lockID: lockID, expiresAt: now.Add(m.ttl)}
		return LockOutcome{CurrentLock: lockID}, nil
	}

	if len(m.locks) > 1024 {
		m.pruneExpiredLocked(now)
	}
	m.locks[fileID] = lockEntry{lockID: lockID, expiresAt: now.Add(m.ttl)}
	return LockOutcome{CurrentLock: lockID}, nil
}

// GetLock implements WOPI GET_LOCK: returns current active lock ID (empty string if unlocked).
func (m *LockManager) GetLock(fileID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.activeLockLocked(fileID, m.now()); ok {
		return cur.lockID
	}
	return ""
}

// RefreshLock implements WOPI REFRESH_LOCK: extends lock TTL if lockID matches;
// returns Conflict (with empty or mismatched CurrentLock) otherwise.
func (m *LockManager) RefreshLock(fileID, lockID string) (LockOutcome, error) {
	if err := validateLockID(lockID); err != nil {
		return LockOutcome{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	cur, ok := m.activeLockLocked(fileID, now)
	if !ok {
		return LockOutcome{
			Conflict:    true,
			CurrentLock: "",
			Reason:      "file is not currently locked",
		}, nil
	}
	if cur.lockID != lockID {
		return LockOutcome{
			Conflict:    true,
			CurrentLock: cur.lockID,
			Reason:      "lock mismatch on REFRESH_LOCK",
		}, nil
	}
	m.locks[fileID] = lockEntry{lockID: lockID, expiresAt: now.Add(m.ttl)}
	return LockOutcome{CurrentLock: lockID}, nil
}

// Unlock implements WOPI UNLOCK: releases lock if lockID matches; returns Conflict otherwise.
func (m *LockManager) Unlock(fileID, lockID string) (LockOutcome, error) {
	if err := validateLockID(lockID); err != nil {
		return LockOutcome{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	cur, ok := m.activeLockLocked(fileID, now)
	if !ok {
		return LockOutcome{
			Conflict:    true,
			CurrentLock: "",
			Reason:      "file is not currently locked",
		}, nil
	}
	if cur.lockID != lockID {
		return LockOutcome{
			Conflict:    true,
			CurrentLock: cur.lockID,
			Reason:      "lock mismatch on UNLOCK",
		}, nil
	}
	delete(m.locks, fileID)
	return LockOutcome{}, nil
}

// UnlockAndRelock implements WOPI UNLOCK_AND_RELOCK atomically.
func (m *LockManager) UnlockAndRelock(fileID, oldLockID, newLockID string) (LockOutcome, error) {
	if err := validateLockID(oldLockID); err != nil {
		return LockOutcome{}, err
	}
	if err := validateLockID(newLockID); err != nil {
		return LockOutcome{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	cur, ok := m.activeLockLocked(fileID, now)
	if !ok {
		return LockOutcome{
			Conflict:    true,
			CurrentLock: "",
			Reason:      "file is not currently locked for UNLOCK_AND_RELOCK",
		}, nil
	}
	if cur.lockID != oldLockID {
		return LockOutcome{
			Conflict:    true,
			CurrentLock: cur.lockID,
			Reason:      "old lock mismatch on UNLOCK_AND_RELOCK",
		}, nil
	}
	m.locks[fileID] = lockEntry{lockID: newLockID, expiresAt: now.Add(m.ttl)}
	return LockOutcome{CurrentLock: newLockID}, nil
}

// VerifyForPut checks whether PutFile is allowed under the current lock state.
// Per MS-WOPI:
//   - If file is locked: request X-WOPI-Lock must match current lock, else 409 Conflict.
//   - If file is unlocked: empty X-WOPI-Lock is permitted; non-empty X-WOPI-Lock conflicts
//     with X-WOPI-Lock: "" so the client knows its lock expired/was lost.
func (m *LockManager) VerifyForPut(fileID, lockID string) LockOutcome {
	m.mu.Lock()
	defer m.mu.Unlock()

	cur, ok := m.activeLockLocked(fileID, m.now())
	if ok {
		if cur.lockID != lockID {
			return LockOutcome{
				Conflict:    true,
				CurrentLock: cur.lockID,
				Reason:      "lock mismatch on PutFile",
			}
		}
		return LockOutcome{CurrentLock: cur.lockID}
	}
	if strings.TrimSpace(lockID) != "" {
		return LockOutcome{
			Conflict:    true,
			CurrentLock: "",
			Reason:      "file is unlocked but PutFile supplied a lock id",
		}
	}
	return LockOutcome{}
}

// ActiveCount returns the number of currently unexpired locks.
func (m *LockManager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredLocked(m.now())
	return len(m.locks)
}

// FileMetaState tracks the latest known SHA-256, size, and version for a file
// so successive CheckFileInfo and PutFile calls stay consistent across saves.
type FileMetaState struct {
	SHA256       string
	Version      string
	Size         int64
	LastModified time.Time
}

// FileStateStore is a concurrency-safe in-memory tracker for updated file versions.
type FileStateStore struct {
	mu     sync.RWMutex
	states map[string]FileMetaState
}

func NewFileStateStore() *FileStateStore {
	return &FileStateStore{states: make(map[string]FileMetaState)}
}

func (s *FileStateStore) SeedIfAbsent(fileID string, st FileMetaState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.states[fileID]; !exists {
		s.states[fileID] = st
	}
}

func (s *FileStateStore) Get(fileID string) (FileMetaState, bool) {
	s.mu.RLock()
	st, ok := s.states[fileID]
	s.mu.RUnlock()
	return st, ok
}

func (s *FileStateStore) Update(fileID string, st FileMetaState) {
	s.mu.Lock()
	s.states[fileID] = st
	s.mu.Unlock()
}
