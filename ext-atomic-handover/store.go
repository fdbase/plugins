package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

const (
	StorageModePG17   = "pg17"
	StorageModeMemory = "memory"
	StorageModeFile   = "file"
)

// HandoverStorage defines the dual-mode persistence contract for ext-atomic-handover:
// isolated PostgreSQL 17 (`app_atomic_handover`) in production, and thread-safe
// memory / atomic local JSON file fallback when DatabaseURL is empty.
type HandoverStorage interface {
	Mode() string
	Close()
	GetPlan(planID string) (*HandoverPlan, bool)
	GetAsset(assetID string) (*LiveAssetState, bool)
	ListPlans() []PlanListItem
	Stats() StoreStats
	Mutate(fn func(plans map[string]*HandoverPlan, assets map[string]*LiveAssetState) error) error
}

// validateStatePath rejects null/control bytes, parent-directory traversal segments,
// and bare root/current paths before any local JSON persistence takes place.
func validateStatePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, '\x00') || strings.ContainsAny(trimmed, "\r\n") {
		return "", errors.New("state_file contains forbidden control characters")
	}
	for _, seg := range strings.Split(filepath.ToSlash(trimmed), "/") {
		if seg == ".." {
			return "", errors.New("state_file path traversal segment \"..\" is forbidden")
		}
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == "/" {
		return "", fmt.Errorf("state_file cannot be %q", cleaned)
	}
	return cleaned, nil
}

// validateStateFilePath preserves backwards-compatible helper naming.
func validateStateFilePath(raw string) (string, error) {
	return validateStatePath(raw)
}
