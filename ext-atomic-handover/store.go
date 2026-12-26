package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/fdbase/plugins/internal/appstorekit"
)

const (
	StorageModePG17   = "pg17"
	StorageModeMemory = "memory"
	StorageModeFile   = "file"
)

func handoverTenantKey(scope appstorekit.TenantScope) string {
	norm := scope.Normalized()
	return norm.OrgID + ":" + norm.SpaceID
}

// HandoverStorage defines the dual-mode tenant-isolated persistence contract for ext-atomic-handover:
// isolated PostgreSQL 17 (`app_atomic_handover` with FORCE RLS) in production, and thread-safe
// tenant-partitioned memory / atomic local JSON file fallback in explicit --dev-ephemeral mode.
type HandoverStorage interface {
	Mode() string
	Close()
	GetPlan(ctx context.Context, scope appstorekit.TenantScope, planID string) (*HandoverPlan, bool)
	GetAsset(ctx context.Context, scope appstorekit.TenantScope, assetID string) (*LiveAssetState, bool)
	ListPlans(ctx context.Context, scope appstorekit.TenantScope) []PlanListItem
	ListAssets(ctx context.Context, scope appstorekit.TenantScope) []LiveAssetState
	Stats(ctx context.Context, scope appstorekit.TenantScope) StoreStats
	Mutate(ctx context.Context, scope appstorekit.TenantScope, fn func(plans map[string]*HandoverPlan, assets map[string]*LiveAssetState) error) error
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
