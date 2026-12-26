package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
	"github.com/fdbase/plugins/internal/appstorekit"
)

// OntologyMutationAudit records one cross-plugin `host.ontology.mutate` invocation performed
// during handover execution or rollback so the handover audit chain captures live fabric state.
type OntologyMutationAudit struct {
	Namespace   string `json:"namespace"`
	ObjectType  string `json:"object_type"`
	ObjectID    string `json:"object_id"`
	Operation   string `json:"operation"`
	FromOwnerID string `json:"from_owner_id"`
	ToOwnerID   string `json:"to_owner_id"`
	Applied     bool   `json:"applied"`
	Error       string `json:"error,omitempty"`
}

type ontologyTargetSpec struct {
	Namespace    string
	ObjectType   string
	ResourceType string
	AssetType    AssetType
}

var defaultHandoverOntologyTargets = []ontologyTargetSpec{
	{Namespace: "crm", ObjectType: "customer", ResourceType: "customer", AssetType: AssetCustomer},
	{Namespace: "erp", ObjectType: "order", ResourceType: "order", AssetType: AssetOrder},
	{Namespace: "erp", ObjectType: "receivable", ResourceType: "receivable", AssetType: AssetReceivable},
	{Namespace: "approval_flow", ObjectType: "approval", ResourceType: "approval", AssetType: AssetApproval},
}

func resolveAssetOntologyTarget(assetType AssetType, meta map[string]any) (namespace, objectType, resourceType string) {
	if len(meta) > 0 {
		if ns, ok := meta["ontology_namespace"].(string); ok && strings.TrimSpace(ns) != "" {
			namespace = strings.TrimSpace(ns)
		}
		if ot, ok := meta["ontology_object_type"].(string); ok && strings.TrimSpace(ot) != "" {
			objectType = strings.TrimSpace(ot)
		}
		if rt, ok := meta["ontology_resource_type"].(string); ok && strings.TrimSpace(rt) != "" {
			resourceType = strings.TrimSpace(rt)
		}
	}
	for _, spec := range defaultHandoverOntologyTargets {
		if spec.AssetType == assetType {
			if namespace == "" {
				namespace = spec.Namespace
			}
			if objectType == "" {
				objectType = spec.ObjectType
			}
			if resourceType == "" {
				resourceType = spec.ResourceType
			}
			return namespace, objectType, resourceType
		}
	}
	if namespace == "" {
		namespace = "workspace"
	}
	if objectType == "" {
		objectType = string(assetType)
	}
	if resourceType == "" {
		resourceType = objectType
	}
	return namespace, objectType, resourceType
}

type handoverPrincipalContextKey struct{}

func withHandoverPrincipal(ctx context.Context, p extsdk.Principal) context.Context {
	return context.WithValue(ctx, handoverPrincipalContextKey{}, p)
}

func principalFromHandoverContext(ctx context.Context, scope appstorekit.TenantScope, fallbackUser string) extsdk.Principal {
	if p, ok := ctx.Value(handoverPrincipalContextKey{}).(extsdk.Principal); ok && strings.TrimSpace(p.UserID) != "" {
		if p.OrgID == "" {
			p.OrgID = scope.OrgID
		}
		if p.SpaceSlug == "" {
			p.SpaceSlug = scope.SpaceID
		}
		return p
	}
	return extsdk.Principal{
		UserID:    fallbackUser,
		OrgID:     scope.OrgID,
		SpaceSlug: scope.SpaceID,
		Role:      extsdk.RoleMember,
	}
}

// discoverOntologyAssets queries cross-plugin assets owned by fromEmployeeID via Wire v2 `host.ontology.query`.
// Returns (assets, connected, error). When offline (wireclient.ErrNotConnected), returns (nil, false, nil).
func (e *HandoverEngine) discoverOntologyAssets(
	ctx context.Context,
	scope appstorekit.TenantScope,
	fromEmployeeID string,
	actor string,
) ([]AssetItem, bool, error) {
	wire := e.wireClient()
	if wire == nil {
		return nil, false, nil
	}
	pr := principalFromHandoverContext(ctx, scope, actor)
	var discovered []AssetItem
	connected := false

	for _, spec := range defaultHandoverOntologyTargets {
		resp, err := wire.HostOntologyQuery(ctx, extsdk.OntologyQueryRequest{
			SpaceID:      scope.SpaceID,
			SpaceSlug:    scope.SpaceID,
			Namespace:    spec.Namespace,
			ObjectType:   spec.ObjectType,
			ResourceType: spec.ResourceType,
			Principal:    pr,
			Filters: []extsdk.WireOntologyFilter{
				{Property: "owner_id", Op: "eq", Value: fromEmployeeID},
			},
			Limit: 200,
		})
		if err != nil {
			if errors.Is(err, wireclient.ErrNotConnected) {
				return nil, false, nil
			}
			// Continue querying remaining namespaces if one domain namespace is absent.
			connected = true
			continue
		}
		connected = true
		if resp == nil {
			continue
		}
		for _, rec := range resp.Records {
			item := wireRecordToHandoverAsset(rec, spec, fromEmployeeID)
			if item.ID != "" {
				discovered = append(discovered, item)
			}
		}
	}
	return discovered, connected, nil
}

func wireRecordToHandoverAsset(rec extsdk.WireOntologyRecord, spec ontologyTargetSpec, fallbackOwner string) AssetItem {
	props := rec.Properties
	id := strings.TrimSpace(rec.ID)
	if id == "" && props != nil {
		if v, ok := props["id"].(string); ok {
			id = strings.TrimSpace(v)
		}
	}
	title := ""
	ownerID := fallbackOwner
	customerID := ""
	customerName := ""
	status := "active"
	currency := "CNY"
	dueDate := ""
	var amountCents int64
	var overdueDays int
	if props != nil {
		if v, ok := props["title"].(string); ok && strings.TrimSpace(v) != "" {
			title = strings.TrimSpace(v)
		} else if v, ok := props["name"].(string); ok && strings.TrimSpace(v) != "" {
			title = strings.TrimSpace(v)
		}
		if v, ok := props["owner_id"].(string); ok && strings.TrimSpace(v) != "" {
			ownerID = strings.TrimSpace(v)
		}
		if v, ok := props["customer_id"].(string); ok {
			customerID = strings.TrimSpace(v)
		}
		if v, ok := props["customer_name"].(string); ok {
			customerName = strings.TrimSpace(v)
		}
		if v, ok := props["status"].(string); ok && strings.TrimSpace(v) != "" {
			status = strings.TrimSpace(v)
		}
		if v, ok := props["currency"].(string); ok && strings.TrimSpace(v) != "" {
			currency = strings.TrimSpace(v)
		}
		if v, ok := props["due_date"].(string); ok {
			dueDate = strings.TrimSpace(v)
		}
		switch amt := props["amount_cents"].(type) {
		case float64:
			amountCents = int64(amt)
		case int64:
			amountCents = amt
		case int:
			amountCents = int64(amt)
		}
		switch od := props["overdue_days"].(type) {
		case float64:
			overdueDays = int(od)
		case int:
			overdueDays = od
		}
	}
	return AssetItem{
		ID:           id,
		Type:         spec.AssetType,
		Title:        title,
		OwnerID:      ownerID,
		CustomerID:   customerID,
		CustomerName: customerName,
		Status:       status,
		AmountCents:  amountCents,
		Currency:     currency,
		OverdueDays:  overdueDays,
		DueDate:      dueDate,
		Metadata: map[string]any{
			"ontology_namespace":     spec.Namespace,
			"ontology_object_type":   spec.ObjectType,
			"ontology_resource_type": spec.ResourceType,
			"ontology_backing_uri":   rec.BackingURI,
		},
	}
}

// mutateOntologyOwnership propagates ownership mutations to cross-plugin Ontology providers via
// Wire v2 `host.ontology.mutate`. Returns (audits, connected). When offline, returns (nil, false).
func (e *HandoverEngine) mutateOntologyOwnership(
	ctx context.Context,
	scope appstorekit.TenantScope,
	executionID string,
	idemKey string,
	actor string,
	targets []ontologyMutationTarget,
) ([]OntologyMutationAudit, bool) {
	wire := e.wireClient()
	if wire == nil || len(targets) == 0 {
		return nil, false
	}
	pr := principalFromHandoverContext(ctx, scope, actor)
	audits := make([]OntologyMutationAudit, 0, len(targets))
	connected := false

	for idx, t := range targets {
		ns, ot, rt := resolveAssetOntologyTarget(t.AssetType, t.Metadata)
		mutKey := ""
		if idemKey != "" {
			mutKey = fmt.Sprintf("%s:%d:%s", idemKey, idx, t.AssetID)
		}
		_, err := wire.HostOntologyMutate(ctx, extsdk.OntologyMutateRequest{
			SpaceID:        scope.SpaceID,
			SpaceSlug:      scope.SpaceID,
			Namespace:      ns,
			ObjectType:     ot,
			ResourceType:   rt,
			Operation:      extsdk.OntologyMutateUpdate,
			ObjectID:       t.AssetID,
			IdempotencyKey: mutKey,
			ExecutionID:    executionID,
			Principal:      pr,
			Patch: map[string]any{
				"owner_id": t.ToOwnerID,
				"status":   t.AfterStatus,
			},
		})
		if err != nil {
			if errors.Is(err, wireclient.ErrNotConnected) && !connected {
				return nil, false
			}
			connected = true
			audits = append(audits, OntologyMutationAudit{
				Namespace:   ns,
				ObjectType:  ot,
				ObjectID:    t.AssetID,
				Operation:   string(extsdk.OntologyMutateUpdate),
				FromOwnerID: t.FromOwnerID,
				ToOwnerID:   t.ToOwnerID,
				Applied:     false,
				Error:       scrubSecrets(err.Error()),
			})
			continue
		}
		connected = true
		audits = append(audits, OntologyMutationAudit{
			Namespace:   ns,
			ObjectType:  ot,
			ObjectID:    t.AssetID,
			Operation:   string(extsdk.OntologyMutateUpdate),
			FromOwnerID: t.FromOwnerID,
			ToOwnerID:   t.ToOwnerID,
			Applied:     true,
		})
	}
	return audits, connected
}

type ontologyMutationTarget struct {
	AssetID     string
	AssetType   AssetType
	FromOwnerID string
	ToOwnerID   string
	AfterStatus string
	Metadata    map[string]any
}
