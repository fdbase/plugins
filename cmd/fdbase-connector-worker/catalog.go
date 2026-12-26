package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// ConnectorKind classifies an official connector adapter hosted by fdbase-connector-worker.
type ConnectorKind string

const (
	KindKB ConnectorKind = "kb"
	KindPM ConnectorKind = "pm"
)

// ConnectorSpec defines immutable metadata, capability profile, and strict egress allowlist
// for one of the 11 official stateless Go KB & PM connectors.
type ConnectorSpec struct {
	Slug          string
	SourceSystem  string
	Kind          ConnectorKind
	DisplayNameEN string
	DisplayNameZH string
	DescriptionEN string
	DescriptionZH string
	Provides      []string
	Scopes        []string
	EgressDomains []string
	DefaultTable  string
	PrimaryKey    string
	CursorField   string
}

var officialConnectors = []ConnectorSpec{
	// 7 KB/Drive/Bitable connectors (cap.kb.connector/v1)
	{
		Slug:          "ext-conn-feishu-docs",
		SourceSystem:  "feishu_docs",
		Kind:          KindKB,
		DisplayNameEN: "Feishu Docs",
		DisplayNameZH: "飞书文档",
		DescriptionEN: "Feishu / Lark Docs knowledge base connector with incremental sync and ACL mirroring.",
		DescriptionZH: "飞书文档知识库连接器，支持增量同步与权限镜像。",
		Provides:      []string{extsdk.CapKBConnectorV1},
		Scopes:        []string{"space:read"},
		EgressDomains: []string{"open.feishu.cn", "open.larksuite.com"},
		DefaultTable:  "feishu_docs",
		PrimaryKey:    "doc_token",
		CursorField:   "updated_at",
	},
	{
		Slug:          "ext-conn-feishu-drive",
		SourceSystem:  "feishu_drive",
		Kind:          KindKB,
		DisplayNameEN: "Feishu Drive",
		DisplayNameZH: "飞书云盘",
		DescriptionEN: "Feishu / Lark Drive connector for folders, documents, and binary attachments.",
		DescriptionZH: "飞书云盘连接器，支持文件夹、文档与二进制附件同步。",
		Provides:      []string{extsdk.CapKBConnectorV1},
		Scopes:        []string{"space:read"},
		EgressDomains: []string{"open.feishu.cn", "open.larksuite.com"},
		DefaultTable:  "feishu_drive_files",
		PrimaryKey:    "file_token",
		CursorField:   "modified_time",
	},
	{
		Slug:          "ext-conn-feishu-bitable",
		SourceSystem:  "feishu_bitable",
		Kind:          KindKB,
		DisplayNameEN: "Feishu Bitable",
		DisplayNameZH: "飞书多维表格",
		DescriptionEN: "Feishu Bitable structured table and knowledge connector.",
		DescriptionZH: "飞书多维表格结构化数据与知识库连接器。",
		Provides:      []string{extsdk.CapKBConnectorV1},
		Scopes:        []string{"space:read", "table:write"},
		EgressDomains: []string{"open.feishu.cn", "open.larksuite.com"},
		DefaultTable:  "bitable_records",
		PrimaryKey:    "record_id",
		CursorField:   "last_modified_time",
	},
	{
		Slug:          "ext-conn-gdrive",
		SourceSystem:  "gdrive",
		Kind:          KindKB,
		DisplayNameEN: "Google Drive",
		DisplayNameZH: "Google Drive 云盘",
		DescriptionEN: "Google Drive knowledge base connector with Drive Changes API delta sync.",
		DescriptionZH: "Google Drive 云盘知识库连接器，支持变更增量同步。",
		Provides:      []string{extsdk.CapKBConnectorV1},
		Scopes:        []string{"space:read"},
		EgressDomains: []string{"www.googleapis.com", "oauth2.googleapis.com", "drive.google.com"},
		DefaultTable:  "gdrive_files",
		PrimaryKey:    "file_id",
		CursorField:   "modified_time",
	},
	{
		Slug:          "ext-conn-notion",
		SourceSystem:  "notion",
		Kind:          KindKB,
		DisplayNameEN: "Notion",
		DisplayNameZH: "Notion",
		DescriptionEN: "Notion workspace pages and databases connector.",
		DescriptionZH: "Notion 工作空间页面与数据库连接器。",
		Provides:      []string{extsdk.CapKBConnectorV1, "tool.notion.import_zip"},
		Scopes:        []string{"space:read"},
		EgressDomains: []string{"api.notion.com", "prod-files-secure.s3.us-west-2.amazonaws.com"},
		DefaultTable:  "notion_pages",
		PrimaryKey:    "page_id",
		CursorField:   "last_edited_time",
	},
	{
		Slug:          "ext-conn-confluence",
		SourceSystem:  "confluence",
		Kind:          KindKB,
		DisplayNameEN: "Confluence",
		DisplayNameZH: "Confluence",
		DescriptionEN: "Atlassian Confluence spaces and pages knowledge base connector.",
		DescriptionZH: "Atlassian Confluence 空间与页面知识库连接器。",
		Provides:      []string{extsdk.CapKBConnectorV1},
		Scopes:        []string{"space:read"},
		EgressDomains: []string{"*.atlassian.net", "api.atlassian.com"},
		DefaultTable:  "confluence_pages",
		PrimaryKey:    "page_id",
		CursorField:   "updated_at",
	},
	{
		Slug:          "ext-conn-m365",
		SourceSystem:  "m365",
		Kind:          KindKB,
		DisplayNameEN: "Microsoft 365 (OneDrive & SharePoint)",
		DisplayNameZH: "Microsoft 365 企业云盘",
		DescriptionEN: "Microsoft 365 OneDrive and SharePoint Graph API knowledge base connector.",
		DescriptionZH: "Microsoft 365 OneDrive 与 SharePoint 知识库连接器。",
		Provides:      []string{extsdk.CapKBConnectorV1},
		Scopes:        []string{"space:read"},
		EgressDomains: []string{"graph.microsoft.com", "login.microsoftonline.com"},
		DefaultTable:  "m365_drive_items",
		PrimaryKey:    "item_id",
		CursorField:   "last_modified_datetime",
	},

	// 4 Bidirectional PM connectors (cap.data.connector/v1)
	{
		Slug:          "ext-conn-github",
		SourceSystem:  "github",
		Kind:          KindPM,
		DisplayNameEN: "GitHub Issues & Projects",
		DisplayNameZH: "GitHub Issues 与项目",
		DescriptionEN: "Bidirectional GitHub Issues and Projects connector with HITL writeback guard.",
		DescriptionZH: "GitHub Issues 与项目双向同步连接器，支持 HITL 写回审批守卫。",
		Provides:      []string{"cap.data.connector/v1"},
		Scopes:        []string{"space:read", "space:write"},
		EgressDomains: []string{"api.github.com"},
		DefaultTable:  "github_issues",
		PrimaryKey:    "issue_id",
		CursorField:   "updated_at",
	},
	{
		Slug:          "ext-conn-linear",
		SourceSystem:  "linear",
		Kind:          KindPM,
		DisplayNameEN: "Linear",
		DisplayNameZH: "Linear",
		DescriptionEN: "Bidirectional Linear issues connector with webhook CDC and HITL writeback guard.",
		DescriptionZH: "Linear 双向项目管理连接器，支持 Webhook CDC 与 HITL 写回守卫。",
		Provides:      []string{"cap.data.connector/v1"},
		Scopes:        []string{"space:read", "space:write"},
		EgressDomains: []string{"api.linear.app"},
		DefaultTable:  "linear_issues",
		PrimaryKey:    "issue_id",
		CursorField:   "updated_at",
	},
	{
		Slug:          "ext-conn-jira",
		SourceSystem:  "jira",
		Kind:          KindPM,
		DisplayNameEN: "Jira",
		DisplayNameZH: "Jira 项目管理",
		DescriptionEN: "Bidirectional Jira issues connector with webhook CDC and HITL writeback guard.",
		DescriptionZH: "Jira 双向项目管理连接器，支持 Webhook CDC 与 HITL 写回守卫。",
		Provides:      []string{"cap.data.connector/v1"},
		Scopes:        []string{"space:read", "space:write"},
		EgressDomains: []string{"*.atlassian.net", "api.atlassian.com"},
		DefaultTable:  "jira_issues",
		PrimaryKey:    "issue_key",
		CursorField:   "updated_at",
	},
	{
		Slug:          "ext-conn-feishu-project",
		SourceSystem:  "feishu_project",
		Kind:          KindPM,
		DisplayNameEN: "Feishu Project",
		DisplayNameZH: "飞书项目",
		DescriptionEN: "Bidirectional Feishu Project work items connector with HITL writeback guard.",
		DescriptionZH: "飞书项目双向同步连接器，支持 HITL 写回审批守卫。",
		Provides:      []string{"cap.data.connector/v1"},
		Scopes:        []string{"space:read", "space:write"},
		EgressDomains: []string{"project.feishu.cn", "open.feishu.cn", "open.larksuite.com"},
		DefaultTable:  "feishu_work_items",
		PrimaryKey:    "work_item_id",
		CursorField:   "updated_at",
	},
}

var connectorCatalogBySlug = func() map[string]ConnectorSpec {
	m := make(map[string]ConnectorSpec, len(officialConnectors))
	for _, spec := range officialConnectors {
		m[spec.Slug] = spec
	}
	return m
}()

// AllConnectorSlugs returns a fresh slice of all 11 official connector slugs in canonical order.
func AllConnectorSlugs() []string {
	out := make([]string, len(officialConnectors))
	for i, spec := range officialConnectors {
		out[i] = spec.Slug
	}
	return out
}

// LookupConnectorSpec returns a deep copy of the ConnectorSpec for slug if official.
func LookupConnectorSpec(slug string) (ConnectorSpec, bool) {
	spec, ok := connectorCatalogBySlug[strings.TrimSpace(slug)]
	if !ok {
		return ConnectorSpec{}, false
	}
	spec.Provides = slices.Clone(spec.Provides)
	spec.Scopes = slices.Clone(spec.Scopes)
	spec.EgressDomains = slices.Clone(spec.EgressDomains)
	return spec, true
}

// SelectConnectorSpecs parses --plugins / FDBASE_WORKER_PLUGINS ("all" or comma-separated slugs).
// Unknown, empty, or duplicate slugs fail closed.
func SelectConnectorSpecs(raw string) ([]ConnectorSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		out := make([]ConnectorSpec, len(officialConnectors))
		for i, spec := range officialConnectors {
			spec.Provides = slices.Clone(spec.Provides)
			spec.Scopes = slices.Clone(spec.Scopes)
			spec.EgressDomains = slices.Clone(spec.EgressDomains)
			out[i] = spec
		}
		return out, nil
	}

	parts := strings.Split(trimmed, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]ConnectorSpec, 0, len(parts))
	for _, part := range parts {
		slug := strings.TrimSpace(part)
		if slug == "" {
			return nil, fmt.Errorf("connector-worker: invalid empty plugin slug in %q", raw)
		}
		if _, dup := seen[slug]; dup {
			return nil, fmt.Errorf("connector-worker: duplicate plugin slug %q", slug)
		}
		spec, ok := LookupConnectorSpec(slug)
		if !ok {
			return nil, fmt.Errorf("connector-worker: unknown connector plugin slug %q (allowed: %s)", slug, strings.Join(AllConnectorSlugs(), ", "))
		}
		seen[slug] = struct{}{}
		out = append(out, spec)
	}
	if len(out) == 0 {
		return nil, errors.New("connector-worker: at least one connector plugin must be selected")
	}
	return out, nil
}

// BuildConnectorManifest constructs and validates an isolated extsdk.ManifestV2 for spec.
func BuildConnectorManifest(spec ConnectorSpec, version, transport, endpoint, socketPath string) (*extsdk.ManifestV2, error) {
	ver := strings.TrimSpace(version)
	if ver == "" {
		ver = Version
	}
	rtEndpoint := ""
	switch transport {
	case "unix_socket":
		if sp := strings.TrimSpace(socketPath); sp != "" && !strings.Contains(sp, "..") {
			rtEndpoint = "unix://" + sp
		}
	default:
		rtEndpoint = strings.TrimSpace(endpoint)
	}

	manifest := &extsdk.ManifestV2{
		SchemaVersion: extsdk.SchemaVersionV2,
		ID:            "fdbase." + spec.Slug,
		Slug:          spec.Slug,
		Version:       ver,
		Name: map[string]string{
			"en":    spec.DisplayNameEN,
			"zh-CN": spec.DisplayNameZH,
		},
		Description: map[string]string{
			"en":    spec.DescriptionEN,
			"zh-CN": spec.DescriptionZH,
		},
		License: "Apache-2.0",
		Runtime: extsdk.RuntimeSpec{
			Tier:        extsdk.TierSidecar,
			Transport:   extsdk.TransportType(transport),
			Endpoint:    rtEndpoint,
			Healthcheck: "/healthz",
		},
		Provides: slices.Clone(spec.Provides),
		Permissions: extsdk.Permissions{
			RequiredRole:  "member",
			Scopes:        slices.Clone(spec.Scopes),
			EgressDomains: slices.Clone(spec.EgressDomains),
		},
	}
	if err := manifest.Validate(); err != nil {
		return nil, fmt.Errorf("connector-worker: manifest validation failed for %s: %w", spec.Slug, err)
	}
	return manifest, nil
}

// BuildCanonicalSchema builds a deterministic DiscoverSchemaResponse for spec.
func BuildCanonicalSchema(spec ConnectorSpec, req extsdk.DiscoverSchemaRequest, now time.Time) *extsdk.DiscoverSchemaResponse {
	tableName := strings.TrimSpace(req.SourceTable)
	if tableName == "" {
		tableName = spec.DefaultTable
	}
	fields := []extsdk.FieldSchemaDescriptor{
		{
			Key:      spec.PrimaryKey,
			Name:     "External ID",
			Type:     "text",
			Required: true,
			Primary:  true,
			ReadOnly: true,
		},
		{
			Key:      "title",
			Name:     "Title",
			Type:     "text",
			Required: true,
		},
		{
			Key:      spec.CursorField,
			Name:     "Updated At",
			Type:     "datetime",
			Required: true,
			ReadOnly: true,
		},
	}
	if spec.Kind == KindPM {
		fields = append(fields,
			extsdk.FieldSchemaDescriptor{Key: "status", Name: "Status", Type: "single_select"},
			extsdk.FieldSchemaDescriptor{Key: "assignee", Name: "Assignee", Type: "text"},
			extsdk.FieldSchemaDescriptor{Key: "body", Name: "Description", Type: "text"},
		)
	} else {
		fields = append(fields,
			extsdk.FieldSchemaDescriptor{Key: "mime_type", Name: "MIME Type", Type: "text", ReadOnly: true},
			extsdk.FieldSchemaDescriptor{Key: "url", Name: "Source URL", Type: "url", ReadOnly: true},
		)
	}

	return &extsdk.DiscoverSchemaResponse{
		SourceSystem: spec.SourceSystem,
		SourceAppID:  req.ConnectorID,
		Tables: []extsdk.TableSchemaDescriptor{
			{
				SourceTable:     tableName,
				SourceAppID:     req.ConnectorID,
				Name:            spec.DisplayNameEN,
				Description:     spec.DescriptionEN,
				PrimaryKeyField: spec.PrimaryKey,
				CursorField:     spec.CursorField,
				ReadOnly:        spec.Kind == KindKB,
				Fields:          fields,
			},
		},
		DiscoveredAt: now,
	}
}

// VerifyPMWebhookSignature performs fail-closed webhook signature verification for PM connectors
// using a transient per-call secret (never stored in slot state).
func VerifyPMWebhookSignature(spec ConnectorSpec, req extsdk.IngestWebhookRequest, secret string) error {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return fmt.Errorf("%s: missing transient webhook_secret", spec.Slug)
	}

	switch spec.SourceSystem {
	case "github":
		sig := headerCI(req.Headers, "X-Hub-Signature-256")
		if !strings.HasPrefix(sig, "sha256=") {
			return errors.New("github webhook missing X-Hub-Signature-256")
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(req.RawBody)
		expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return errors.New("github webhook signature mismatch")
		}
		return nil

	case "linear":
		sig := headerCI(req.Headers, "Linear-Signature")
		if sig == "" {
			return errors.New("linear webhook missing Linear-Signature")
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(req.RawBody)
		expected := hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return errors.New("linear webhook signature mismatch")
		}
		return nil

	case "jira":
		sig := headerCI(req.Headers, "X-Hub-Signature")
		if sig == "" {
			sig = headerCI(req.Headers, "X-Atlassian-Webhook-Signature")
		}
		if !strings.HasPrefix(sig, "sha256=") {
			return errors.New("jira webhook missing sha256 signature header")
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(req.RawBody)
		expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expected), []byte(sig)) {
			return errors.New("jira webhook signature mismatch")
		}
		return nil

	case "feishu_project":
		sig := headerCI(req.Headers, "X-Lark-Signature")
		ts := headerCI(req.Headers, "X-Lark-Request-Timestamp")
		nonce := headerCI(req.Headers, "X-Lark-Request-Nonce")
		if sig != "" && ts != "" {
			h := sha256.New()
			h.Write([]byte(ts))
			h.Write([]byte(nonce))
			h.Write([]byte(secret))
			h.Write(req.RawBody)
			expected := hex.EncodeToString(h.Sum(nil))
			if !hmac.Equal([]byte(expected), []byte(sig)) {
				return errors.New("feishu-project webhook signature mismatch")
			}
			return nil
		}
		var payload struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(req.RawBody, &payload); err == nil && payload.Token != "" {
			if subtle.ConstantTimeCompare([]byte(payload.Token), []byte(secret)) == 1 {
				return nil
			}
		}
		return errors.New("feishu-project webhook verification failed")

	default:
		return fmt.Errorf("%s: unsupported webhook connector", spec.Slug)
	}
}

func headerCI(headers map[string]string, name string) string {
	if len(headers) == 0 {
		return ""
	}
	if v, ok := headers[name]; ok {
		return strings.TrimSpace(v)
	}
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
