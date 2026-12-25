// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package extdifyruntime

import (
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

func TestEmbeddedManifestV2Valid(t *testing.T) {
	m, err := ParseEmbeddedManifest()
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest() error = %v", err)
	}
	if m.SchemaVersion != extsdk.SchemaVersionV2 {
		t.Fatalf("schemaVersion = %q, want %q", m.SchemaVersion, extsdk.SchemaVersionV2)
	}
	if m.Slug != "ext-dify-runtime" {
		t.Fatalf("slug = %q, want ext-dify-runtime", m.Slug)
	}
	if m.License != "Apache-2.0" {
		t.Fatalf("license = %q, want Apache-2.0", m.License)
	}
	if m.Runtime.Tier != extsdk.TierContainer {
		t.Fatalf("runtime.tier = %q, want %q", m.Runtime.Tier, extsdk.TierContainer)
	}
	if m.Runtime.Healthcheck != "/healthz" {
		t.Fatalf("runtime.healthcheck = %q, want /healthz", m.Runtime.Healthcheck)
	}
	if len(m.Provides) < 3 {
		t.Fatalf("expected >= 3 provided capabilities, got %v", m.Provides)
	}
	if m.Events == nil || len(m.Events.Emits) == 0 {
		t.Fatalf("expected concrete emitted events in manifest")
	}
	hasLLMScope := false
	for _, s := range m.Permissions.Scopes {
		if s == "model:llm" {
			hasLLMScope = true
			break
		}
	}
	if !hasLLMScope {
		t.Fatalf("expected permissions.scopes to include model:llm for host.llm.invoke, got %v", m.Permissions.Scopes)
	}
}
