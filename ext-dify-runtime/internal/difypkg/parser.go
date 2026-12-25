// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package difypkg

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

var validEntrypointRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)*$`)

// I18nText unmarshals either a localized mapping (en_US, zh_Hans, ...) or a plain YAML string.
type I18nText map[string]string

// UnmarshalYAML decodes localized mappings or plain scalar strings.
func (t *I18nText) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	switch node.Kind {
	case yaml.ScalarNode:
		*t = I18nText{"en_US": strings.TrimSpace(node.Value)}
		return nil
	case yaml.MappingNode:
		m := make(map[string]string, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			k := node.Content[i].Value
			v := node.Content[i+1].Value
			if k != "" {
				m[k] = v
			}
		}
		*t = m
		return nil
	default:
		return nil
	}
}

// Pick returns the best human-readable text preferring en_US, then zh_Hans, then any non-empty value.
func (t I18nText) Pick() string {
	if len(t) == 0 {
		return ""
	}
	for _, key := range []string{"en_US", "en", "zh_Hans", "zh-CN", "zh_CN"} {
		if v := strings.TrimSpace(t[key]); v != "" {
			return v
		}
	}
	for _, v := range t {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// ToolDescription unmarshals Dify's {human: I18nText, llm: string} or flat I18nText.
type ToolDescription struct {
	Human I18nText `yaml:"human" json:"human,omitempty"`
	LLM   string   `yaml:"llm" json:"llm,omitempty"`
}

// UnmarshalYAML accepts structured {human, llm} maps, plain localized maps, or scalar strings.
func (d *ToolDescription) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	if node.Kind == yaml.ScalarNode {
		d.Human = I18nText{"en_US": strings.TrimSpace(node.Value)}
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return nil
	}
	hasStructured := false
	for i := 0; i+1 < len(node.Content); i += 2 {
		k := node.Content[i].Value
		if k == "human" || k == "llm" {
			hasStructured = true
			break
		}
	}
	if hasStructured {
		type rawToolDesc ToolDescription
		var r rawToolDesc
		if err := node.Decode(&r); err != nil {
			return err
		}
		*d = ToolDescription(r)
		return nil
	}
	var flat I18nText
	if err := flat.UnmarshalYAML(node); err != nil {
		return err
	}
	d.Human = flat
	return nil
}

// Best returns the LLM description if present, falling back to human description.
func (d ToolDescription) Best() string {
	if s := strings.TrimSpace(d.LLM); s != "" {
		return s
	}
	return d.Human.Pick()
}

// CredentialField describes a single provider credential or subscription field.
type CredentialField struct {
	Name        string        `yaml:"name" json:"name"`
	Type        string        `yaml:"type" json:"type"`
	Required    bool          `yaml:"required" json:"required,omitempty"`
	Default     any           `yaml:"default" json:"default,omitempty"`
	Label       I18nText      `yaml:"label" json:"label,omitempty"`
	Placeholder I18nText      `yaml:"placeholder" json:"placeholder,omitempty"`
	Help        I18nText      `yaml:"help" json:"help,omitempty"`
	URL         string        `yaml:"url" json:"url,omitempty"`
	Options     []ParamOption `yaml:"options" json:"options,omitempty"`
}

// CredentialFieldList unmarshals either a YAML sequence of CredentialField or a map keyed by field name.
type CredentialFieldList []CredentialField

// UnmarshalYAML decodes both list-style and map-style credential definitions.
func (c *CredentialFieldList) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	switch node.Kind {
	case yaml.SequenceNode:
		var list []CredentialField
		if err := node.Decode(&list); err != nil {
			return err
		}
		*c = list
		return nil
	case yaml.MappingNode:
		out := make([]CredentialField, 0, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i].Value
			var field CredentialField
			if err := node.Content[i+1].Decode(&field); err != nil {
				return err
			}
			if field.Name == "" {
				field.Name = key
			}
			out = append(out, field)
		}
		*c = out
		return nil
	default:
		return nil
	}
}

// PermissionSpec models manifest.yaml resource.permission.
type PermissionSpec struct {
	Tool     *TogglePermission  `yaml:"tool" json:"tool,omitempty"`
	Model    *ModelPermission   `yaml:"model" json:"model,omitempty"`
	Node     *TogglePermission  `yaml:"node" json:"node,omitempty"`
	Endpoint *TogglePermission  `yaml:"endpoint" json:"endpoint,omitempty"`
	App      *TogglePermission  `yaml:"app" json:"app,omitempty"`
	Storage  *StoragePermission `yaml:"storage" json:"storage,omitempty"`
}

type TogglePermission struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
}

type ModelPermission struct {
	Enabled       bool `yaml:"enabled" json:"enabled"`
	LLM           bool `yaml:"llm" json:"llm"`
	TextEmbedding bool `yaml:"text_embedding" json:"text_embedding"`
	Rerank        bool `yaml:"rerank" json:"rerank"`
	TTS           bool `yaml:"tts" json:"tts"`
	Speech2Text   bool `yaml:"speech2text" json:"speech2text"`
	Moderation    bool `yaml:"moderation" json:"moderation"`
}

type StoragePermission struct {
	Enabled bool  `yaml:"enabled" json:"enabled"`
	Size    int64 `yaml:"size" json:"size"`
}

func (p *PermissionSpec) AllowStorage() bool {
	return p != nil && p.Storage != nil && p.Storage.Enabled
}

func (p *PermissionSpec) StorageMaxBytes() int64 {
	if !p.AllowStorage() {
		return 0
	}
	if p.Storage.Size <= 0 {
		return 1 << 20 // 1 MiB default if enabled without explicit size
	}
	return p.Storage.Size
}

func (p *PermissionSpec) AllowLLM() bool {
	return p != nil && p.Model != nil && p.Model.Enabled && p.Model.LLM
}

// PluginManifest models a Dify plugin root manifest.yaml.
type PluginManifest struct {
	Author      string   `yaml:"author" json:"author"`
	Name        string   `yaml:"name" json:"name"`
	Version     string   `yaml:"version" json:"version"`
	Type        string   `yaml:"type" json:"type"`
	Label       I18nText `yaml:"label" json:"label,omitempty"`
	Description I18nText `yaml:"description" json:"description,omitempty"`
	Icon        string   `yaml:"icon" json:"icon,omitempty"`
	IconDark    string   `yaml:"icon_dark" json:"icon_dark,omitempty"`
	Tags        []string `yaml:"tags" json:"tags,omitempty"`
	Privacy     string   `yaml:"privacy" json:"privacy,omitempty"`
	Meta        struct {
		Version            string   `yaml:"version" json:"version"`
		Arch               []string `yaml:"arch" json:"arch,omitempty"`
		MinimumDifyVersion string   `yaml:"minimum_dify_version" json:"minimum_dify_version,omitempty"`
		Runner             struct {
			Language   string `yaml:"language" json:"language"`
			Version    string `yaml:"version" json:"version"`
			Entrypoint string `yaml:"entrypoint" json:"entrypoint"`
		} `yaml:"runner" json:"runner"`
	} `yaml:"meta" json:"meta"`
	Resource struct {
		Memory     int64           `yaml:"memory" json:"memory"`
		Permission *PermissionSpec `yaml:"permission" json:"permission,omitempty"`
	} `yaml:"resource" json:"resource"`
	Plugins struct {
		Tools           []string `yaml:"tools" json:"tools,omitempty"`
		Triggers        []string `yaml:"triggers" json:"triggers,omitempty"`
		Datasources     []string `yaml:"datasources" json:"datasources,omitempty"`
		Models          []string `yaml:"models" json:"models,omitempty"`
		Endpoints       []string `yaml:"endpoints" json:"endpoints,omitempty"`
		AgentStrategies []string `yaml:"agent_strategies" json:"agent_strategies,omitempty"`
	} `yaml:"plugins" json:"plugins"`
}

// PluginID returns canonical "<author>/<name>".
func (m PluginManifest) PluginID() string {
	author := strings.TrimSpace(m.Author)
	name := strings.TrimSpace(m.Name)
	if author == "" {
		return name
	}
	return author + "/" + name
}

// IdentitySpec is shared across provider, tool, trigger event, and datasource YAML files.
type IdentitySpec struct {
	Author      string   `yaml:"author" json:"author,omitempty"`
	Name        string   `yaml:"name" json:"name"`
	Label       I18nText `yaml:"label" json:"label,omitempty"`
	Description I18nText `yaml:"description" json:"description,omitempty"`
	Icon        string   `yaml:"icon" json:"icon,omitempty"`
	Tags        []string `yaml:"tags" json:"tags,omitempty"`
}

// OAuthSchema declares OAuth2 client & credential fields.
type OAuthSchema struct {
	ClientSchema      CredentialFieldList `yaml:"client_schema" json:"client_schema,omitempty"`
	CredentialsSchema CredentialFieldList `yaml:"credentials_schema" json:"credentials_schema,omitempty"`
}

// SubscriptionConstructor declares trigger subscription parameters and auth.
type SubscriptionConstructor struct {
	Parameters        []ParamDecl         `yaml:"parameters" json:"parameters,omitempty"`
	CredentialsSchema CredentialFieldList `yaml:"credentials_schema" json:"credentials_schema,omitempty"`
	OAuthSchema       *OAuthSchema        `yaml:"oauth_schema" json:"oauth_schema,omitempty"`
}

// ProviderSpec models provider/*.yaml for tools, triggers, and datasources.
type ProviderSpec struct {
	Kind                    string                   `yaml:"-" json:"kind"` // "tool" | "trigger" | "datasource"
	Identity                IdentitySpec             `yaml:"identity" json:"identity"`
	ProviderType            string                   `yaml:"provider_type" json:"provider_type,omitempty"`
	CredentialsForProvider  CredentialFieldList      `yaml:"credentials_for_provider" json:"credentials_for_provider,omitempty"`
	CredentialsSchema       CredentialFieldList      `yaml:"credentials_schema" json:"credentials_schema,omitempty"`
	SubscriptionSchema      CredentialFieldList      `yaml:"subscription_schema" json:"subscription_schema,omitempty"`
	SubscriptionConstructor *SubscriptionConstructor `yaml:"subscription_constructor" json:"subscription_constructor,omitempty"`
	OAuthSchema             *OAuthSchema             `yaml:"oauth_schema" json:"oauth_schema,omitempty"`
	Tools                   []string                 `yaml:"tools" json:"tools,omitempty"`
	Events                  []string                 `yaml:"events" json:"events,omitempty"`
	Datasources             []string                 `yaml:"datasources" json:"datasources,omitempty"`
}

// EffectiveCredentials merges provider credential fields from all Dify provider variants.
func (p ProviderSpec) EffectiveCredentials() []CredentialField {
	var out []CredentialField
	seen := make(map[string]struct{})
	add := func(list []CredentialField) {
		for _, f := range list {
			if f.Name == "" {
				continue
			}
			if _, ok := seen[f.Name]; ok {
				continue
			}
			seen[f.Name] = struct{}{}
			out = append(out, f)
		}
	}
	add(p.CredentialsForProvider)
	add(p.CredentialsSchema)
	if p.SubscriptionConstructor != nil {
		add(p.SubscriptionConstructor.CredentialsSchema)
	}
	add(p.SubscriptionSchema)
	return out
}

// EffectiveOAuth returns the active OAuthSchema (top-level or under subscription_constructor).
func (p ProviderSpec) EffectiveOAuth() *OAuthSchema {
	if p.OAuthSchema != nil {
		return p.OAuthSchema
	}
	if p.SubscriptionConstructor != nil {
		return p.SubscriptionConstructor.OAuthSchema
	}
	return nil
}

// ParamOption describes an enum choice for select/checkbox parameters.
type ParamOption struct {
	Value any      `yaml:"value" json:"value"`
	Label I18nText `yaml:"label" json:"label,omitempty"`
}

// ParamDecl describes a Dify tool/trigger/datasource parameter.
type ParamDecl struct {
	Name             string        `yaml:"name" json:"name"`
	Type             string        `yaml:"type" json:"type"`
	Required         bool          `yaml:"required" json:"required,omitempty"`
	Multiple         bool          `yaml:"multiple" json:"multiple,omitempty"`
	Default          any           `yaml:"default" json:"default,omitempty"`
	Min              *float64      `yaml:"min" json:"min,omitempty"`
	Max              *float64      `yaml:"max" json:"max,omitempty"`
	Precision        *int          `yaml:"precision" json:"precision,omitempty"`
	Form             string        `yaml:"form" json:"form,omitempty"`
	Label            I18nText      `yaml:"label" json:"label,omitempty"`
	HumanDescription I18nText      `yaml:"human_description" json:"human_description,omitempty"`
	Description      I18nText      `yaml:"description" json:"description,omitempty"`
	LLMDescription   string        `yaml:"llm_description" json:"llm_description,omitempty"`
	Placeholder      I18nText      `yaml:"placeholder" json:"placeholder,omitempty"`
	Options          []ParamOption `yaml:"options" json:"options,omitempty"`
}

// ToolDecl models tools/*.yaml.
type ToolDecl struct {
	Identity     IdentitySpec    `yaml:"identity" json:"identity"`
	Description  ToolDescription `yaml:"description" json:"description"`
	Parameters   []ParamDecl     `yaml:"parameters" json:"parameters,omitempty"`
	OutputSchema map[string]any  `yaml:"output_schema" json:"output_schema,omitempty"`
}

// TriggerEventDecl models events/*.yaml or triggers/*.yaml.
type TriggerEventDecl struct {
	Identity     IdentitySpec    `yaml:"identity" json:"identity"`
	Description  ToolDescription `yaml:"description" json:"description"`
	Parameters   []ParamDecl     `yaml:"parameters" json:"parameters,omitempty"`
	OutputSchema map[string]any  `yaml:"output_schema" json:"output_schema,omitempty"`
}

// DatasourceDecl models datasources/*.yaml.
type DatasourceDecl struct {
	Identity     IdentitySpec    `yaml:"identity" json:"identity"`
	Description  ToolDescription `yaml:"description" json:"description"`
	Parameters   []ParamDecl     `yaml:"parameters" json:"parameters,omitempty"`
	OutputSchema map[string]any  `yaml:"output_schema" json:"output_schema,omitempty"`
}

// Package holds a fully parsed Dify plugin package.
type Package struct {
	RootDir        string
	Manifest       PluginManifest
	ToolProviders  []ParsedToolProvider
	Triggers       []ParsedTriggerProvider
	Datasources    []ParsedDatasourceProvider
}

type ParsedToolProvider struct {
	Provider ProviderSpec
	Tools    []ToolDecl
}

type ParsedTriggerProvider struct {
	Provider ProviderSpec
	Events   []TriggerEventDecl
}

type ParsedDatasourceProvider struct {
	Provider    ProviderSpec
	Datasources []DatasourceDecl
}

// ParseDir parses an unpacked Dify plugin directory into a Package.
func ParseDir(rootDir string) (*Package, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("difypkg: resolve root dir: %w", err)
	}
	manifestBytes, err := readContainedFile(absRoot, "manifest.yaml")
	if err != nil {
		return nil, fmt.Errorf("difypkg: read manifest.yaml: %w", err)
	}
	var manifest PluginManifest
	if err := yaml.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, fmt.Errorf("difypkg: parse manifest.yaml: %w", err)
	}
	if strings.TrimSpace(manifest.Name) == "" {
		return nil, errors.New("difypkg: manifest.yaml missing name")
	}
	if ep := strings.TrimSpace(manifest.Meta.Runner.Entrypoint); ep != "" {
		if len(ep) > 128 || !validEntrypointRe.MatchString(ep) {
			return nil, fmt.Errorf("difypkg: invalid runner entrypoint %q", ep)
		}
	}

	pkg := &Package{
		RootDir:  absRoot,
		Manifest: manifest,
	}

	for _, rel := range manifest.Plugins.Tools {
		prov, err := parseProviderFile(absRoot, rel, "tool")
		if err != nil {
			return nil, fmt.Errorf("difypkg: parse tool provider %q: %w", rel, err)
		}
		var tools []ToolDecl
		for _, toolRel := range prov.Tools {
			raw, err := readContainedFile(absRoot, toolRel)
			if err != nil {
				return nil, fmt.Errorf("difypkg: read tool %q: %w", toolRel, err)
			}
			var td ToolDecl
			if err := yaml.Unmarshal(raw, &td); err != nil {
				return nil, fmt.Errorf("difypkg: parse tool %q: %w", toolRel, err)
			}
			tools = append(tools, td)
		}
		pkg.ToolProviders = append(pkg.ToolProviders, ParsedToolProvider{Provider: prov, Tools: tools})
	}

	for _, rel := range manifest.Plugins.Triggers {
		prov, err := parseProviderFile(absRoot, rel, "trigger")
		if err != nil {
			return nil, fmt.Errorf("difypkg: parse trigger provider %q: %w", rel, err)
		}
		var events []TriggerEventDecl
		for _, evRel := range prov.Events {
			raw, err := readContainedFile(absRoot, evRel)
			if err != nil {
				return nil, fmt.Errorf("difypkg: read trigger event %q: %w", evRel, err)
			}
			var ed TriggerEventDecl
			if err := yaml.Unmarshal(raw, &ed); err != nil {
				return nil, fmt.Errorf("difypkg: parse trigger event %q: %w", evRel, err)
			}
			events = append(events, ed)
		}
		pkg.Triggers = append(pkg.Triggers, ParsedTriggerProvider{Provider: prov, Events: events})
	}

	for _, rel := range manifest.Plugins.Datasources {
		prov, err := parseProviderFile(absRoot, rel, "datasource")
		if err != nil {
			return nil, fmt.Errorf("difypkg: parse datasource provider %q: %w", rel, err)
		}
		var dss []DatasourceDecl
		for _, dsRel := range prov.Datasources {
			raw, err := readContainedFile(absRoot, dsRel)
			if err != nil {
				return nil, fmt.Errorf("difypkg: read datasource %q: %w", dsRel, err)
			}
			var dd DatasourceDecl
			if err := yaml.Unmarshal(raw, &dd); err != nil {
				return nil, fmt.Errorf("difypkg: parse datasource %q: %w", dsRel, err)
			}
			dss = append(dss, dd)
		}
		pkg.Datasources = append(pkg.Datasources, ParsedDatasourceProvider{Provider: prov, Datasources: dss})
	}

	return pkg, nil
}

// UnpackAndParse extracts raw .difypkg bytes into destDir and parses the resulting plugin package.
func UnpackAndParse(raw []byte, destDir string, opts UnpackOptions) (*Package, error) {
	if err := UnpackBytes(raw, destDir, opts); err != nil {
		return nil, err
	}
	return ParseDir(destDir)
}

func parseProviderFile(absRoot, rel, kind string) (ProviderSpec, error) {
	raw, err := readContainedFile(absRoot, rel)
	if err != nil {
		return ProviderSpec{}, err
	}
	var prov ProviderSpec
	if err := yaml.Unmarshal(raw, &prov); err != nil {
		return ProviderSpec{}, err
	}
	prov.Kind = kind
	return prov, nil
}

func readContainedFile(absRoot, rel string) ([]byte, error) {
	cleanRel, err := sanitizeArchivePath(rel)
	if err != nil {
		return nil, err
	}
	if cleanRel == "" {
		return nil, fmt.Errorf("%w: empty relative path %q", ErrPathTraversal, rel)
	}
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, fmt.Errorf("difypkg: open root dir: %w", err)
	}
	defer root.Close()

	if err := ensureNoSymlinkComponents(root, cleanRel); err != nil {
		return nil, err
	}
	st, err := root.Lstat(cleanRel)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %q", ErrSymlinkDenied, rel)
	}
	if st.Size() > DefaultMaxFileBytes {
		return nil, fmt.Errorf("%w: yaml file %q exceeds %d bytes", ErrZipBomb, rel, DefaultMaxFileBytes)
	}
	f, err := root.Open(cleanRel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, DefaultMaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > DefaultMaxFileBytes {
		return nil, fmt.Errorf("%w: yaml file %q exceeds %d bytes", ErrZipBomb, rel, DefaultMaxFileBytes)
	}
	return data, nil
}
