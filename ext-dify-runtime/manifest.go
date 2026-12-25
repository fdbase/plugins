// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

// Package extdifyruntime exports the embedded FDBase extension manifest for ext-dify-runtime.
package extdifyruntime

import (
	_ "embed"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

// EmbeddedManifestJSON returns a copy of the embedded fdbase-extension.json bytes.
func EmbeddedManifestJSON() []byte {
	cp := make([]byte, len(embeddedManifest))
	copy(cp, embeddedManifest)
	return cp
}

// ParseEmbeddedManifest parses and validates the embedded ManifestV2.
func ParseEmbeddedManifest() (*extsdk.ManifestV2, error) {
	return extsdk.ParseManifestV2(embeddedManifest)
}
