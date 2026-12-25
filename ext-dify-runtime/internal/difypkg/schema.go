// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package difypkg

import (
	"fmt"
	"strings"
)

const (
	// EcosystemDify identifies tools, triggers, and datasources projected from .difypkg packages.
	EcosystemDify = "dify"
	// DefaultPluginSlug is the FDBase extension slug for this runtime.
	DefaultPluginSlug = "ext-dify-runtime"
)

// FDBaseToolSpec is the normalized FDBase ext/wire v2 ToolSpec enriched with
// Phase 2 ecosystem metadata (ecosystem, credential_schema, dynamic_options, category).
type FDBaseToolSpec struct {
	Name             string         `json:"name"`
	Title            string         `json:"title,omitempty"`
	Description      string         `json:"description"`
	PluginSlug       string         `json:"plugin_slug,omitempty"`
	Ecosystem        string         `json:"ecosystem"`
	Category         string         `json:"category,omitempty"`
	RiskLevel        string         `json:"risk_level,omitempty"`
	ReadOnly         bool           `json:"read_only,omitempty"`
	RequiredScopes   []string       `json:"required_scopes,omitempty"`
	InputSchema      map[string]any `json:"input_schema,omitempty"`
	OutputSchema     map[string]any `json:"output_schema,omitempty"`
	CredentialSchema map[string]any `json:"credential_schema,omitempty"`
	DynamicOptions   []string       `json:"dynamic_options,omitempty"`

	// Routing metadata for ext-dify-runtime execution dispatch.
	DifyPluginID string `json:"dify_plugin_id,omitempty"`
	DifyProvider string `json:"dify_provider,omitempty"`
	DifyTool     string `json:"dify_tool,omitempty"`
	DifyKind     string `json:"dify_kind,omitempty"` // "tool" | "datasource"
}

// FDBaseTriggerSpec describes a Dify Trigger event exposed to FDBase Workflow v2.
type FDBaseTriggerSpec struct {
	Name             string         `json:"name"`
	EventType        string         `json:"event_type"`
	Title            string         `json:"title,omitempty"`
	Description      string         `json:"description"`
	Ecosystem        string         `json:"ecosystem"`
	DifyPluginID     string         `json:"dify_plugin_id"`
	DifyProvider     string         `json:"dify_provider"`
	DifyEvent        string         `json:"dify_event"`
	InputSchema      map[string]any `json:"input_schema,omitempty"`
	OutputSchema     map[string]any `json:"output_schema,omitempty"`
	CredentialSchema map[string]any `json:"credential_schema,omitempty"`
	DynamicOptions   []string       `json:"dynamic_options,omitempty"`
}

// ToolSpecs projects all Dify Tools and Datasources in pkg into FDBase ToolSpec entries.
// Canonical naming: "dify__<provider>__<tool>".
func (p *Package) ToolSpecs() []FDBaseToolSpec {
	if p == nil {
		return nil
	}
	var specs []FDBaseToolSpec
	pluginID := p.Manifest.PluginID()

	for _, tp := range p.ToolProviders {
		providerName := tp.Provider.Identity.Name
		if providerName == "" {
			providerName = p.Manifest.Name
		}
		credSchema := BuildCredentialSchema(tp.Provider)
		category := pickCategory(tp.Provider.Identity.Tags, p.Manifest.Tags, "tool")

		for _, tool := range tp.Tools {
			toolName := tool.Identity.Name
			if toolName == "" {
				continue
			}
			inputSchema, dynOpts := BuildParametersSchema(tool.Parameters)
			title := tool.Identity.Label.Pick()
			if title == "" {
				title = toolName
			}
			desc := tool.Description.Best()
			if desc == "" {
				desc = title
			}
			specs = append(specs, FDBaseToolSpec{
				Name:             CanonicalToolName(providerName, toolName),
				Title:            title,
				Description:      desc,
				PluginSlug:       DefaultPluginSlug,
				Ecosystem:        EcosystemDify,
				Category:         category,
				RiskLevel:        "L1",
				RequiredScopes:   []string{"workflow:execute"},
				InputSchema:      inputSchema,
				OutputSchema:     cloneSchemaMap(tool.OutputSchema),
				CredentialSchema: cloneSchemaMap(credSchema),
				DynamicOptions:   dynOpts,
				DifyPluginID:     pluginID,
				DifyProvider:     providerName,
				DifyTool:         toolName,
				DifyKind:         "tool",
			})
		}
	}

	for _, dp := range p.Datasources {
		providerName := dp.Provider.Identity.Name
		if providerName == "" {
			providerName = p.Manifest.Name
		}
		credSchema := BuildCredentialSchema(dp.Provider)
		category := pickCategory(dp.Provider.Identity.Tags, p.Manifest.Tags, "datasource")

		for _, ds := range dp.Datasources {
			dsName := ds.Identity.Name
			if dsName == "" {
				continue
			}
			inputSchema, dynOpts := BuildParametersSchema(ds.Parameters)
			title := ds.Identity.Label.Pick()
			if title == "" {
				title = dsName
			}
			desc := ds.Description.Best()
			if desc == "" {
				desc = title
			}
			specs = append(specs, FDBaseToolSpec{
				Name:             CanonicalToolName(providerName, dsName),
				Title:            title,
				Description:      desc,
				PluginSlug:       DefaultPluginSlug,
				Ecosystem:        EcosystemDify,
				Category:         category,
				RiskLevel:        "L0",
				ReadOnly:         true,
				RequiredScopes:   []string{"space:read"},
				InputSchema:      inputSchema,
				OutputSchema:     cloneSchemaMap(ds.OutputSchema),
				CredentialSchema: cloneSchemaMap(credSchema),
				DynamicOptions:   dynOpts,
				DifyPluginID:     pluginID,
				DifyProvider:     providerName,
				DifyTool:         dsName,
				DifyKind:         "datasource",
			})
		}
	}

	return specs
}

// TriggerSpecs projects all Dify Trigger events in pkg into FDBaseTriggerSpec entries.
func (p *Package) TriggerSpecs() []FDBaseTriggerSpec {
	if p == nil {
		return nil
	}
	var specs []FDBaseTriggerSpec
	pluginID := p.Manifest.PluginID()

	for _, tr := range p.Triggers {
		providerName := tr.Provider.Identity.Name
		if providerName == "" {
			providerName = p.Manifest.Name
		}
		credSchema := BuildCredentialSchema(tr.Provider)
		for _, ev := range tr.Events {
			evName := ev.Identity.Name
			if evName == "" {
				continue
			}
			inputSchema, dynOpts := BuildParametersSchema(ev.Parameters)
			if tr.Provider.SubscriptionConstructor != nil {
				for _, sp := range tr.Provider.SubscriptionConstructor.Parameters {
					if sp.Type == "dynamic-select" && sp.Name != "" {
						dynOpts = appendUnique(dynOpts, sp.Name)
					}
				}
			}
			title := ev.Identity.Label.Pick()
			if title == "" {
				title = evName
			}
			desc := ev.Description.Best()
			if desc == "" {
				desc = title
			}
			specs = append(specs, FDBaseTriggerSpec{
				Name:             CanonicalToolName(providerName, evName),
				EventType:        fmt.Sprintf("ext.%s.%s.%s", DefaultPluginSlug, sanitizeIdent(providerName), sanitizeIdent(evName)),
				Title:            title,
				Description:      desc,
				Ecosystem:        EcosystemDify,
				DifyPluginID:     pluginID,
				DifyProvider:     providerName,
				DifyEvent:        evName,
				InputSchema:      inputSchema,
				OutputSchema:     cloneSchemaMap(ev.OutputSchema),
				CredentialSchema: cloneSchemaMap(credSchema),
				DynamicOptions:   dynOpts,
			})
		}
	}

	return specs
}

// CanonicalToolName formats "dify__<provider>__<tool>".
func CanonicalToolName(provider, tool string) string {
	return "dify__" + sanitizeIdent(provider) + "__" + sanitizeIdent(tool)
}

func sanitizeIdent(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), "_")
	if res == "" {
		return "unnamed"
	}
	return res
}

// BuildParametersSchema converts Dify tool/event parameters into a JSON Schema object
// and returns the names of any parameters that require dynamic option resolution.
func BuildParametersSchema(params []ParamDecl) (map[string]any, []string) {
	props := make(map[string]any, len(params))
	var required []string
	var dynamicOpts []string

	for _, p := range params {
		if strings.TrimSpace(p.Name) == "" {
			continue
		}
		prop := mapDifyParamType(p)
		if title := p.Label.Pick(); title != "" {
			prop["title"] = title
		}
		if desc := firstNonEmpty(p.HumanDescription.Pick(), p.Description.Pick(), p.LLMDescription); desc != "" {
			prop["description"] = desc
		}
		if p.Default != nil {
			prop["default"] = p.Default
		}
		if p.Min != nil {
			prop["minimum"] = *p.Min
		}
		if p.Max != nil {
			prop["maximum"] = *p.Max
		}
		if p.Form != "" {
			prop["x-dify-form"] = p.Form
		}
		if p.Type == "dynamic-select" {
			prop["x-dynamic-options"] = true
			dynamicOpts = appendUnique(dynamicOpts, p.Name)
		}
		props[p.Name] = prop
		if p.Required {
			required = append(required, p.Name)
		}
	}

	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema, dynamicOpts
}

func mapDifyParamType(p ParamDecl) map[string]any {
	t := strings.ToLower(strings.TrimSpace(p.Type))
	prop := make(map[string]any)

	var enumVals []any
	for _, opt := range p.Options {
		if opt.Value != nil {
			enumVals = append(enumVals, opt.Value)
		}
	}

	switch t {
	case "number", "float", "integer":
		if t == "integer" {
			prop["type"] = "integer"
		} else {
			prop["type"] = "number"
		}
	case "boolean", "bool":
		prop["type"] = "boolean"
	case "secret-input":
		prop["type"] = "string"
		prop["format"] = "password"
		prop["writeOnly"] = true
		prop["x-secret"] = true
	case "select", "dynamic-select":
		if p.Multiple {
			prop["type"] = "array"
			item := map[string]any{"type": "string"}
			if len(enumVals) > 0 {
				item["enum"] = enumVals
			}
			prop["items"] = item
		} else {
			prop["type"] = "string"
			if len(enumVals) > 0 {
				prop["enum"] = enumVals
			}
		}
	case "checkbox":
		if p.Multiple || len(enumVals) > 0 {
			prop["type"] = "array"
			item := map[string]any{"type": "string"}
			if len(enumVals) > 0 {
				item["enum"] = enumVals
			}
			prop["items"] = item
		} else {
			prop["type"] = "boolean"
		}
	case "files":
		prop["type"] = "array"
		prop["items"] = map[string]any{"type": "object", "x-fdbase-type": "file"}
	case "file":
		prop["type"] = "object"
		prop["x-fdbase-type"] = "file"
	case "array":
		prop["type"] = "array"
	case "object", "json", "model-selector", "app-selector", "any":
		prop["type"] = "object"
		if t != "object" {
			prop["x-dify-type"] = t
		}
	default:
		prop["type"] = "string"
		if len(enumVals) > 0 {
			prop["enum"] = enumVals
		}
	}
	return prop
}

// BuildCredentialSchema projects Dify provider credentials and OAuth schema into
// an FDBase Vault-compatible JSON Schema.
func BuildCredentialSchema(prov ProviderSpec) map[string]any {
	creds := prov.EffectiveCredentials()
	oauth := prov.EffectiveOAuth()
	if len(creds) == 0 && oauth == nil {
		return nil
	}

	props := make(map[string]any, len(creds))
	var required []string
	for _, f := range creds {
		prop := map[string]any{"type": "string"}
		switch strings.ToLower(strings.TrimSpace(f.Type)) {
		case "secret-input":
			prop["format"] = "password"
			prop["writeOnly"] = true
			prop["x-secret"] = true
		case "boolean":
			prop["type"] = "boolean"
		case "number":
			prop["type"] = "number"
		case "select":
			var enums []any
			for _, o := range f.Options {
				if o.Value != nil {
					enums = append(enums, o.Value)
				}
			}
			if len(enums) > 0 {
				prop["enum"] = enums
			}
		}
		if title := f.Label.Pick(); title != "" {
			prop["title"] = title
		}
		if help := f.Help.Pick(); help != "" {
			prop["description"] = help
		}
		if f.Default != nil {
			prop["default"] = f.Default
		}
		props[f.Name] = prop
		if f.Required {
			required = append(required, f.Name)
		}
	}

	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	if oauth != nil {
		oauthMeta := map[string]any{
			"supported": true,
		}
		var credFields []string
		for _, cf := range oauth.CredentialsSchema {
			if cf.Name != "" {
				credFields = append(credFields, cf.Name)
			}
		}
		if len(credFields) > 0 {
			oauthMeta["credential_fields"] = credFields
		}
		schema["x-oauth2"] = oauthMeta
	}
	return schema
}

func pickCategory(provTags, manifestTags []string, fallback string) string {
	for _, list := range [][]string{provTags, manifestTags} {
		for _, t := range list {
			if s := strings.TrimSpace(t); s != "" {
				return s
			}
		}
	}
	return fallback
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func appendUnique(list []string, item string) []string {
	for _, existing := range list {
		if existing == item {
			return list
		}
	}
	return append(list, item)
}

func cloneSchemaMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		if m, ok := v.(map[string]any); ok {
			dst[k] = cloneSchemaMap(m)
		} else {
			dst[k] = v
		}
	}
	return dst
}
