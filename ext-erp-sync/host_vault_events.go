package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

const erpVaultRefPrefix = "vault:"

func erpVaultKey(connectionID string) string {
	return "erp_conn:" + strings.TrimSpace(connectionID) + ":creds"
}

// storeCredentialsInHostVault persists ERP credentials into the host microkernel Vault
// (`host.vault.put`) when a live Wire v2 host client is attached. Returns (vaultRef, true)
// when stored in host Vault, or ("", false) when offline so callers fall back to SecretBox.
func (e *SyncEngine) storeCredentialsInHostVault(ctx context.Context, connID string, creds ConnectionCredentials) (string, bool) {
	wire := e.wireClient()
	if wire == nil {
		return "", false
	}
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return "", false
	}
	payload := sealedCredentialsPayload{
		AppKey:    creds.AppKey,
		AppSecret: creds.AppSecret,
		Password:  creds.Password,
		Token:     creds.Token,
		DSN:       creds.DSN,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", false
	}
	key := erpVaultKey(connID)
	_, err = wire.HostVaultPut(ctx, extsdk.WireHostVaultParams{
		OrgID:   scope.OrgID,
		SpaceID: scope.SpaceID,
		Key:     key,
		Value:   string(raw),
	})
	if err != nil {
		// Fall back cleanly to local AES-256-GCM SecretBox when host Vault is offline/unavailable.
		return "", false
	}
	return erpVaultRefPrefix + key, true
}

// loadCredentialsFromHostVault fetches ERP credentials from the host microkernel Vault
// (`host.vault.get`) when conn.SecretRef references this connection's own canonical host vault key.
func (e *SyncEngine) loadCredentialsFromHostVault(ctx context.Context, conn *ERPConnection) (ConnectionCredentials, bool) {
	wire := e.wireClient()
	if wire == nil || conn == nil || !strings.HasPrefix(conn.SecretRef, erpVaultRefPrefix) {
		return ConnectionCredentials{}, false
	}
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return ConnectionCredentials{}, false
	}
	key := strings.TrimPrefix(conn.SecretRef, erpVaultRefPrefix)
	expectedKey := erpVaultKey(conn.ConnectionID)
	if strings.TrimSpace(key) == "" || key != expectedKey {
		return ConnectionCredentials{}, false
	}
	res, err := wire.HostVaultGet(ctx, extsdk.WireHostVaultParams{
		OrgID:   scope.OrgID,
		SpaceID: scope.SpaceID,
		Key:     key,
	})
	if err != nil || res == nil || !res.Found || strings.TrimSpace(res.Value) == "" {
		return ConnectionCredentials{}, false
	}
	var payload sealedCredentialsPayload
	if err := json.Unmarshal([]byte(res.Value), &payload); err != nil {
		return ConnectionCredentials{}, false
	}
	return ConnectionCredentials{
		AppKey:    payload.AppKey,
		AppSecret: payload.AppSecret,
		Password:  payload.Password,
		Token:     payload.Token,
		DSN:       payload.DSN,
	}, true
}

// deleteCredentialsFromHostVault removes a deleted connection's own canonical credentials
// from host Vault (best-effort), strictly verifying key ownership before deleting.
func (e *SyncEngine) deleteCredentialsFromHostVault(ctx context.Context, connID, secretRef string) {
	wire := e.wireClient()
	if wire == nil || !strings.HasPrefix(secretRef, erpVaultRefPrefix) {
		return
	}
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return
	}
	key := strings.TrimPrefix(secretRef, erpVaultRefPrefix)
	expectedKey := erpVaultKey(connID)
	if strings.TrimSpace(key) == "" || key != expectedKey {
		return
	}
	_, _ = wire.HostVaultDelete(ctx, extsdk.WireHostVaultParams{
		OrgID:   scope.OrgID,
		SpaceID: scope.SpaceID,
		Key:     key,
	})
}

// emitOntologySyncEvent publishes a lean, secret-free CloudEvent over Wire v2 `event.emit`
// whenever a live ERP sync commits ontology changes (or a conflict resolution mutates an ERP record).
func (e *SyncEngine) emitOntologySyncEvent(ctx context.Context, report *SyncRunReport) {
	wire := e.wireClient()
	if wire == nil || report == nil || report.DryRun {
		return
	}
	if report.CreatedCount+report.UpdatedCount+report.ConflictCount == 0 {
		return
	}
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return
	}
	payloadMap := map[string]any{
		"schema_version": extsdk.EventDataSchemaV1,
		"source_plugin":  DefaultPluginSlug,
		"namespace":      "erp_sync",
		"entity_type":    report.EntityType,
		"connection_id":  report.ConnectionID,
		"adapter_kind":   report.AdapterKind,
		"run_id":         report.RunID,
		"status":         report.Status,
		"created_count":  report.CreatedCount,
		"updated_count":  report.UpdatedCount,
		"conflict_count": report.ConflictCount,
		"cursor_after":   report.CursorAfter,
		"ontology_uri":   fmt.Sprintf("ontology://erp_sync/%s", report.EntityType),
	}
	raw, err := json.Marshal(payloadMap)
	if err != nil || len(raw) >= extsdk.MaxEventDataBytes {
		return
	}
	_, err = wire.EventEmit(ctx, extsdk.WireEventEmitParams{
		EventType:  extsdk.EventConnectorProjectionSynced,
		OrgID:      scope.OrgID,
		SpaceID:    scope.SpaceID,
		SubjectURI: fmt.Sprintf("fdb://%s/ext:%s/sync_run/%s", scope.SpaceID, DefaultPluginSlug, report.RunID),
		DedupeKey:  "erp-sync:" + report.RunID,
		Payload:    raw,
	})
	if err != nil && !errors.Is(err, wireclient.ErrNotConnected) {
		return
	}
}

func (e *SyncEngine) emitOntologyConflictResolvedEvent(ctx context.Context, rec *SyncedRecord) {
	wire := e.wireClient()
	if wire == nil || rec == nil {
		return
	}
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return
	}
	payloadMap := map[string]any{
		"schema_version": extsdk.EventDataSchemaV1,
		"source_plugin":  DefaultPluginSlug,
		"namespace":      "erp_sync",
		"action":         "conflict_resolved",
		"record_id":      rec.RecordID,
		"entity_type":    rec.EntityType,
		"connection_id":  rec.ConnectionID,
		"resolution":     rec.Resolution,
		"version":        rec.Version,
		"ontology_uri":   fmt.Sprintf("ontology://erp_sync/%s", rec.EntityType),
	}
	raw, err := json.Marshal(payloadMap)
	if err != nil || len(raw) >= extsdk.MaxEventDataBytes {
		return
	}
	_, _ = wire.EventEmit(ctx, extsdk.WireEventEmitParams{
		EventType:  extsdk.EventConnectorProjectionSynced,
		OrgID:      scope.OrgID,
		SpaceID:    scope.SpaceID,
		SubjectURI: fmt.Sprintf("fdb://%s/ext:%s/record/%s", scope.SpaceID, DefaultPluginSlug, rec.RecordID),
		DedupeKey:  fmt.Sprintf("erp-resolve:%s:v%d", rec.RecordID, rec.Version),
		Payload:    raw,
	})
}
