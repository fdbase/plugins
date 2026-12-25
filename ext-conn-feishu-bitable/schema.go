package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

const (
	// MethodConnectorDiscoverSchema is the canonical ext/wire v2 RPC method and tool name
	// for external table schema discovery.
	MethodConnectorDiscoverSchema = "connector.discover_schema"

	sourceSystemFeishuBitable = "feishu_bitable"
)

// Feishu Bitable OpenAPI field_type integer constants.
const (
	feishuFieldText         = 1
	feishuFieldNumber       = 2
	feishuFieldSingleSelect = 3
	feishuFieldMultiSelect  = 4
	feishuFieldDateTime     = 5
	feishuFieldCheckbox     = 7
	feishuFieldUser         = 11
	feishuFieldPhone        = 13
	feishuFieldURL          = 15
	feishuFieldAttachment   = 17
	feishuFieldSingleLink   = 18
	feishuFieldLookup       = 19
	feishuFieldFormula      = 20
	feishuFieldDuplexLink   = 21
	feishuFieldLocation     = 22
	feishuFieldGroupChat    = 23
	feishuFieldCreatedTime  = 1001
	feishuFieldModifiedTime = 1002
	feishuFieldCreatedBy    = 1003
	feishuFieldModifiedBy   = 1004
	feishuFieldAutoNumber   = 1005
)

// DiscoverSchemaRequest is wire-compatible with FDBase L2 extsdk.DiscoverSchemaRequest.
type DiscoverSchemaRequest struct {
	ConnectorID  string            `json:"connector_id"`
	SpaceSlug    string            `json:"space_slug"`
	SourceURL    string            `json:"source_url,omitempty"`
	SourceTable  string            `json:"source_table,omitempty"`
	IncludeViews bool              `json:"include_views,omitempty"`
	Config       map[string]any    `json:"config,omitempty"`
	Secrets      map[string]string `json:"secrets,omitempty"`
}

// ConnectorDiscoverSchemaParams is the wire v2 RPC envelope for `connector.discover_schema`.
type ConnectorDiscoverSchemaParams struct {
	Principal extsdk.Principal      `json:"principal,omitempty"`
	Request   DiscoverSchemaRequest `json:"request"`
}

// FieldOptionDescriptor matches extsdk.FieldOptionDescriptor.
type FieldOptionDescriptor struct {
	ID    string `json:"id,omitempty"`
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
}

// FieldRelationMeta matches extsdk.FieldRelationMeta.
type FieldRelationMeta struct {
	TargetTableID   string `json:"target_table_id"`
	TargetTableName string `json:"target_table_name,omitempty"`
	TargetFieldKey  string `json:"target_field_key,omitempty"`
	Bidirectional   bool   `json:"bidirectional,omitempty"`
	Multiple        bool   `json:"multiple,omitempty"`
}

// FieldSchemaDescriptor matches extsdk.FieldSchemaDescriptor.
type FieldSchemaDescriptor struct {
	Key           string                  `json:"key"`
	SourceFieldID string                  `json:"source_field_id,omitempty"`
	Name          string                  `json:"name"`
	Type          string                  `json:"type"`
	SourceType    string                  `json:"source_type,omitempty"`
	Required      bool                    `json:"required,omitempty"`
	Primary       bool                    `json:"primary,omitempty"`
	ReadOnly      bool                    `json:"read_only,omitempty"`
	Description   string                  `json:"description,omitempty"`
	Options       []FieldOptionDescriptor `json:"options,omitempty"`
	Relation      *FieldRelationMeta      `json:"relation,omitempty"`
	CurrencyCode  string                  `json:"currency_code,omitempty"`
	Precision     int                     `json:"precision,omitempty"`
	Metadata      map[string]any          `json:"metadata,omitempty"`
}

// TableSchemaDescriptor matches extsdk.TableSchemaDescriptor.
type TableSchemaDescriptor struct {
	SourceTable     string                  `json:"source_table"`
	SourceAppID     string                  `json:"source_app_id,omitempty"`
	Name            string                  `json:"name"`
	Description     string                  `json:"description,omitempty"`
	PrimaryKeyField string                  `json:"primary_key_field,omitempty"`
	CursorField     string                  `json:"cursor_field,omitempty"`
	ReadOnly        bool                    `json:"read_only,omitempty"`
	Fields          []FieldSchemaDescriptor `json:"fields"`
	Metadata        map[string]any          `json:"metadata,omitempty"`
}

// DiscoverSchemaResponse matches extsdk.DiscoverSchemaResponse.
type DiscoverSchemaResponse struct {
	SourceSystem string                  `json:"source_system"`
	SourceAppID  string                  `json:"source_app_id,omitempty"`
	Tables       []TableSchemaDescriptor `json:"tables"`
	ShadowStats  *ShadowStats            `json:"shadow_stats,omitempty"`
	DiscoveredAt time.Time               `json:"discovered_at,omitempty"`
}

// ParsedBitableRef describes a parsed Feishu/Lark Bitable or Wiki node URL.
type ParsedBitableRef struct {
	Kind      string // "base" | "wiki"
	AppToken  string // populated directly for /base/{app_token}
	NodeToken string // populated for /wiki/{node_token}
	TableID   string // optional ?table={table_id}
	ViewID    string // optional ?view={view_id}
	Host      string
}

var reValidFieldKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// ParseFeishuBitableURL parses a Feishu or Lark Bitable URL:
//   - https://*.feishu.cn/base/{app_token}?table={table_id}&view={view_id}
//   - https://*.larksuite.com/base/{app_token}?table={table_id}
//   - https://*.feishu.cn/wiki/{node_token}?table={table_id}
//   - https://*.larksuite.com/wiki/{node_token}?table={table_id}
func ParseFeishuBitableURL(rawURL string, allowCustomHost bool) (ParsedBitableRef, error) {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return ParsedBitableRef{}, errors.New("empty feishu bitable URL")
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return ParsedBitableRef{}, errors.New("invalid feishu bitable URL")
	}
	if u.User != nil {
		return ParsedBitableRef{}, errors.New("feishu bitable URL must not contain embedded credentials")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !allowCustomHost {
		if !strings.EqualFold(u.Scheme, "https") {
			return ParsedBitableRef{}, fmt.Errorf("feishu bitable URL must use https scheme (got %q)", u.Scheme)
		}
		if isForbiddenHost(host) || !isAllowedFeishuWebHost(host) {
			return ParsedBitableRef{}, fmt.Errorf("feishu bitable URL host %q is not an official feishu.cn or larksuite.com domain", host)
		}
	} else {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return ParsedBitableRef{}, fmt.Errorf("unsupported URL scheme %q", u.Scheme)
		}
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	q := u.Query()
	tableID := strings.TrimSpace(q.Get("table"))
	viewID := strings.TrimSpace(q.Get("view"))

	for i := 0; i < len(parts)-1; i++ {
		seg := strings.ToLower(strings.TrimSpace(parts[i]))
		tok := strings.TrimSpace(parts[i+1])
		if tok == "" {
			continue
		}
		switch seg {
		case "base":
			return ParsedBitableRef{
				Kind:     "base",
				AppToken: tok,
				TableID:  tableID,
				ViewID:   viewID,
				Host:     host,
			}, nil
		case "wiki":
			return ParsedBitableRef{
				Kind:      "wiki",
				NodeToken: tok,
				TableID:   tableID,
				ViewID:    viewID,
				Host:      host,
			}, nil
		}
	}
	return ParsedBitableRef{}, fmt.Errorf("URL path %q does not contain /base/{app_token} or /wiki/{node_token}", u.Path)
}

func isAllowedFeishuWebHost(host string) bool {
	return host == "feishu.cn" || strings.HasSuffix(host, ".feishu.cn") ||
		host == "larksuite.com" || strings.HasSuffix(host, ".larksuite.com")
}

// resolveBitableTarget resolves (appToken, tableID) from explicit config, source_url (including Wiki nodes),
// or source_table ("{app_token}:{table_id}" or "{table_id}").
func (c *Connector) resolveBitableTarget(
	ctx context.Context,
	baseURL, bearerToken, sourceURL, sourceTable string,
	cfg map[string]any,
	secrets ...string,
) (appToken string, tableID string, err error) {
	if raw, ok := cfg["app_token"].(string); ok {
		appToken = strings.TrimSpace(raw)
	}
	if raw, ok := cfg["table_id"].(string); ok {
		tableID = strings.TrimSpace(raw)
	}
	if strings.TrimSpace(sourceURL) == "" {
		if raw, ok := cfg["source_url"].(string); ok {
			sourceURL = strings.TrimSpace(raw)
		}
	}

	if sourceURL != "" {
		parsed, pErr := ParseFeishuBitableURL(sourceURL, c.cfg.AllowCustomBase)
		if pErr != nil {
			return "", "", pErr
		}
		if parsed.TableID != "" && tableID == "" {
			tableID = parsed.TableID
		}
		switch parsed.Kind {
		case "base":
			if appToken == "" {
				appToken = parsed.AppToken
			}
		case "wiki":
			resolvedApp, objType, wErr := c.resolveWikiBitableNode(ctx, baseURL, bearerToken, parsed.NodeToken, secrets...)
			if wErr != nil {
				return "", "", wErr
			}
			if objType != "" && !strings.EqualFold(objType, "bitable") {
				return "", "", fmt.Errorf("wiki node %q has obj_type %q, expected \"bitable\"", parsed.NodeToken, objType)
			}
			appToken = resolvedApp
		}
	}

	st := strings.TrimSpace(sourceTable)
	if st != "" {
		if idx := strings.IndexByte(st, ':'); idx > 0 {
			left := strings.TrimSpace(st[:idx])
			right := strings.TrimSpace(st[idx+1:])
			if appToken == "" {
				appToken = left
			}
			if tableID == "" && right != "" {
				tableID = right
			}
		} else if tableID == "" {
			tableID = st
		}
	}

	if appToken == "" {
		return "", "", errors.New("feishu bitable app_token could not be resolved (provide source_url, config.app_token, or app_token:table_id)")
	}
	return appToken, tableID, nil
}

func (c *Connector) resolveWikiBitableNode(ctx context.Context, baseURL, bearerToken, nodeToken string, secrets ...string) (string, string, error) {
	targetURL := fmt.Sprintf("%s/open-apis/wiki/v2/spaces/get_node?token=%s", baseURL, url.QueryEscape(nodeToken))
	allSecrets := append([]string{bearerToken}, secrets...)
	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		return req, nil
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Node struct {
				NodeToken string `json:"node_token"`
				ObjToken  string `json:"obj_token"`
				ObjType   string `json:"obj_type"`
				Title     string `json:"title"`
			} `json:"node"`
		} `json:"data"`
	}
	if _, _, err := c.doFeishuJSON(ctx, bucketMeta, makeReq, &resp, allSecrets...); err != nil {
		return "", "", err
	}
	if resp.Code != 0 {
		return "", "", fmt.Errorf("feishu wiki get_node error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, allSecrets...))
	}
	objToken := strings.TrimSpace(resp.Data.Node.ObjToken)
	if objToken == "" {
		return "", "", fmt.Errorf("feishu wiki node %q returned empty obj_token", nodeToken)
	}
	return objToken, strings.TrimSpace(resp.Data.Node.ObjType), nil
}

type feishuBitableTable struct {
	TableID  string `json:"table_id"`
	Revision int64  `json:"revision"`
	Name     string `json:"name"`
}

func (c *Connector) listBitableTables(ctx context.Context, baseURL, bearerToken, appToken string, secrets ...string) ([]feishuBitableTable, error) {
	allSecrets := append([]string{bearerToken}, secrets...)
	var out []feishuBitableTable
	pageToken := ""
	for page := 0; page < 50; page++ {
		q := url.Values{}
		q.Set("page_size", "100")
		if pageToken != "" {
			q.Set("page_token", pageToken)
		}
		targetURL := fmt.Sprintf("%s/open-apis/bitable/v1/apps/%s/tables?%s", baseURL, url.PathEscape(appToken), q.Encode())
		makeReq := func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+bearerToken)
			return req, nil
		}
		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Items     []feishuBitableTable `json:"items"`
				PageToken string               `json:"page_token"`
				HasMore   bool                 `json:"has_more"`
			} `json:"data"`
		}
		if _, _, err := c.doFeishuJSON(ctx, bucketMeta, makeReq, &resp, allSecrets...); err != nil {
			return nil, err
		}
		if resp.Code != 0 {
			return nil, fmt.Errorf("feishu list tables error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, allSecrets...))
		}
		out = append(out, resp.Data.Items...)
		next := strings.TrimSpace(resp.Data.PageToken)
		if !resp.Data.HasMore || next == "" || next == pageToken {
			break
		}
		pageToken = next
	}
	return out, nil
}

type feishuFieldOption struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color int    `json:"color"`
}

type feishuFieldProperty struct {
	Options       []feishuFieldOption `json:"options,omitempty"`
	Formatter     string              `json:"formatter,omitempty"`
	DateFormatter string              `json:"date_formatter,omitempty"`
	AutoFill      bool                `json:"auto_fill,omitempty"`
	Multiple      *bool               `json:"multiple,omitempty"`
	TableID       string              `json:"table_id,omitempty"`
	TableName     string              `json:"table_name,omitempty"`
	BackFieldName string              `json:"back_field_name,omitempty"`
	BackFieldID   string              `json:"back_field_id,omitempty"`
	CurrencyCode  string              `json:"currency_code,omitempty"`
	FormulaExpr   string              `json:"formula_expression,omitempty"`
	Rating        *struct {
		Symbol string `json:"symbol,omitempty"`
	} `json:"rating,omitempty"`
	Min float64 `json:"min,omitempty"`
	Max float64 `json:"max,omitempty"`
}

type feishuBitableField struct {
	FieldID     string               `json:"field_id"`
	FieldName   string               `json:"field_name"`
	Type        int                  `json:"type"`
	UIType      string               `json:"ui_type,omitempty"`
	IsPrimary   bool                 `json:"is_primary,omitempty"`
	Description any                  `json:"description,omitempty"`
	Property    *feishuFieldProperty `json:"property,omitempty"`
}

func (c *Connector) fetchBitableFields(ctx context.Context, baseURL, bearerToken, appToken, tableID string, secrets ...string) ([]feishuBitableField, error) {
	allSecrets := append([]string{bearerToken}, secrets...)
	var out []feishuBitableField
	pageToken := ""
	for page := 0; page < 50; page++ {
		q := url.Values{}
		q.Set("page_size", "100")
		if pageToken != "" {
			q.Set("page_token", pageToken)
		}
		targetURL := fmt.Sprintf("%s/open-apis/bitable/v1/apps/%s/tables/%s/fields?%s",
			baseURL, url.PathEscape(appToken), url.PathEscape(tableID), q.Encode())
		makeReq := func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+bearerToken)
			return req, nil
		}
		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Items     []feishuBitableField `json:"items"`
				PageToken string               `json:"page_token"`
				HasMore   bool                 `json:"has_more"`
			} `json:"data"`
		}
		if _, _, err := c.doFeishuJSON(ctx, bucketMeta, makeReq, &resp, allSecrets...); err != nil {
			return nil, err
		}
		if resp.Code != 0 {
			return nil, fmt.Errorf("feishu list fields error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, allSecrets...))
		}
		out = append(out, resp.Data.Items...)
		next := strings.TrimSpace(resp.Data.PageToken)
		if !resp.Data.HasMore || next == "" || next == pageToken {
			break
		}
		pageToken = next
	}
	return out, nil
}

// mapFeishuOptionColor maps Feishu's 0..54 option color indices to Tone UI semantic color tokens.
func mapFeishuOptionColor(idx int) string {
	palette := []string{
		"tone-blue",
		"tone-cyan",
		"tone-teal",
		"tone-green",
		"tone-lime",
		"tone-amber",
		"tone-orange",
		"tone-red",
		"tone-rose",
		"tone-purple",
		"tone-indigo",
		"tone-slate",
	}
	if idx < 0 {
		idx = -idx
	}
	return palette[idx%len(palette)]
}

func extractFeishuFieldDescription(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if text, ok := v["text"].(string); ok {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

func normalizeFieldKey(fieldID string, idx int) string {
	k := strings.TrimSpace(fieldID)
	if reValidFieldKey.MatchString(k) {
		return k
	}
	var b strings.Builder
	b.WriteString("fld_")
	for _, r := range k {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() <= 4 {
		b.WriteString(strconv.Itoa(idx + 1))
	}
	res := b.String()
	if len(res) > 64 {
		res = res[:64]
	}
	return res
}

func inferNumberPrecision(formatter string) int {
	if idx := strings.IndexByte(formatter, '.'); idx >= 0 {
		count := 0
		for i := idx + 1; i < len(formatter); i++ {
			if formatter[i] == '0' || formatter[i] == '#' {
				count++
			} else {
				break
			}
		}
		if count > 12 {
			count = 12
		}
		return count
	}
	return 0
}

// mapFeishuField converts a single Feishu bitable/v1 field metadata record into FDBase FieldSchemaDescriptor.
func mapFeishuField(f feishuBitableField, idx int) FieldSchemaDescriptor {
	key := normalizeFieldKey(f.FieldID, idx)
	name := strings.TrimSpace(f.FieldName)
	if name == "" {
		name = key
	}
	meta := map[string]any{
		"feishu_field_type": f.Type,
	}
	if f.UIType != "" {
		meta["feishu_ui_type"] = f.UIType
	}

	desc := FieldSchemaDescriptor{
		Key:           key,
		SourceFieldID: strings.TrimSpace(f.FieldID),
		Name:          name,
		SourceType:    fmt.Sprintf("feishu_type_%d", f.Type),
		Primary:       f.IsPrimary,
		ReadOnly:      IsReadOnlyFeishuFieldType(f.Type),
		Description:   extractFeishuFieldDescription(f.Description),
		Metadata:      meta,
	}

	switch f.Type {
	case feishuFieldText:
		desc.Type = "text"
		if strings.EqualFold(f.UIType, "Barcode") {
			meta["feishu_subtype"] = "barcode"
		}

	case feishuFieldNumber:
		desc.Type = "number"
		uiLower := strings.ToLower(strings.TrimSpace(f.UIType))
		switch {
		case uiLower == "currency" || (f.Property != nil && strings.TrimSpace(f.Property.CurrencyCode) != ""):
			desc.Type = "currency"
			if f.Property != nil && strings.TrimSpace(f.Property.CurrencyCode) != "" {
				desc.CurrencyCode = strings.TrimSpace(f.Property.CurrencyCode)
			} else {
				desc.CurrencyCode = "CNY"
			}
		case uiLower == "progress" || (f.Property != nil && strings.Contains(f.Property.Formatter, "%")):
			desc.Type = "percent"
		case uiLower == "rating" || (f.Property != nil && f.Property.Rating != nil):
			desc.Type = "rating"
		}
		if f.Property != nil && f.Property.Formatter != "" {
			desc.Precision = inferNumberPrecision(f.Property.Formatter)
			meta["formatter"] = f.Property.Formatter
		}

	case feishuFieldSingleSelect:
		desc.Type = "select"
		desc.Options = mapFeishuOptions(f.Property)

	case feishuFieldMultiSelect:
		desc.Type = "multi_select"
		desc.Options = mapFeishuOptions(f.Property)

	case feishuFieldDateTime:
		desc.Type = "date"
		if f.Property != nil && (strings.Contains(f.Property.DateFormatter, "HH") || strings.Contains(f.Property.DateFormatter, "mm")) {
			desc.Type = "datetime"
		}
		if f.Property != nil && f.Property.DateFormatter != "" {
			meta["date_formatter"] = f.Property.DateFormatter
		}

	case feishuFieldCheckbox:
		desc.Type = "checkbox"

	case feishuFieldUser:
		desc.Type = "user"
		meta["user_id_type"] = "union_id"
		if f.Property != nil && f.Property.Multiple != nil {
			meta["multiple"] = *f.Property.Multiple
		}

	case feishuFieldPhone:
		desc.Type = "phone"

	case feishuFieldURL:
		desc.Type = "url"

	case feishuFieldAttachment:
		desc.Type = "attachment"

	case feishuFieldSingleLink:
		desc.Type = "link"
		multiple := true
		targetTable := ""
		targetTableName := ""
		if f.Property != nil {
			targetTable = strings.TrimSpace(f.Property.TableID)
			targetTableName = strings.TrimSpace(f.Property.TableName)
			if f.Property.Multiple != nil {
				multiple = *f.Property.Multiple
			}
		}
		if targetTable != "" {
			desc.Relation = &FieldRelationMeta{
				TargetTableID:   targetTable,
				TargetTableName: targetTableName,
				Bidirectional:   false,
				Multiple:        multiple,
			}
		}

	case feishuFieldLookup:
		desc.Type = "lookup"
		desc.ReadOnly = true

	case feishuFieldFormula:
		desc.Type = "formula"
		desc.ReadOnly = true
		if f.Property != nil && f.Property.FormulaExpr != "" {
			meta["formula_expression"] = f.Property.FormulaExpr
		}

	case feishuFieldDuplexLink:
		desc.Type = "link"
		multiple := true
		targetTable := ""
		targetTableName := ""
		targetFieldKey := ""
		if f.Property != nil {
			targetTable = strings.TrimSpace(f.Property.TableID)
			targetTableName = strings.TrimSpace(f.Property.TableName)
			if f.Property.Multiple != nil {
				multiple = *f.Property.Multiple
			}
			if bf := strings.TrimSpace(f.Property.BackFieldID); reValidFieldKey.MatchString(bf) {
				targetFieldKey = bf
			}
		}
		if targetTable != "" {
			desc.Relation = &FieldRelationMeta{
				TargetTableID:   targetTable,
				TargetTableName: targetTableName,
				TargetFieldKey:  targetFieldKey,
				Bidirectional:   true,
				Multiple:        multiple,
			}
		}

	case feishuFieldLocation:
		desc.Type = "text"
		meta["feishu_subtype"] = "location"

	case feishuFieldGroupChat:
		desc.Type = "json"
		meta["feishu_subtype"] = "group_chat"

	case feishuFieldCreatedTime:
		desc.Type = "created_time"
		desc.ReadOnly = true

	case feishuFieldModifiedTime:
		desc.Type = "updated_time"
		desc.ReadOnly = true

	case feishuFieldCreatedBy:
		desc.Type = "created_by"
		desc.ReadOnly = true

	case feishuFieldModifiedBy:
		desc.Type = "updated_by"
		desc.ReadOnly = true

	case feishuFieldAutoNumber:
		desc.Type = "auto_number"
		desc.ReadOnly = true

	default:
		desc.Type = "json"
	}

	return desc
}

func mapFeishuOptions(prop *feishuFieldProperty) []FieldOptionDescriptor {
	if prop == nil || len(prop.Options) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(prop.Options))
	opts := make([]FieldOptionDescriptor, 0, len(prop.Options))
	for _, o := range prop.Options {
		name := strings.TrimSpace(o.Name)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		opts = append(opts, FieldOptionDescriptor{
			ID:    strings.TrimSpace(o.ID),
			Name:  name,
			Color: mapFeishuOptionColor(o.Color),
		})
	}
	return opts
}

// discoverSchema implements `connector.discover_schema`.
func (c *Connector) discoverSchema(ctx context.Context, req DiscoverSchemaRequest) (*DiscoverSchemaResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secrets := mergeSecretsFromConfig(req.Config, req.Secrets)
	defer extsdk.ClearSecrets(secrets)
	secretVals := collectSecretValues(secrets)

	baseURL, err := c.resolveBaseURL(req.Config)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	tokRes, err := c.fetchTenantAccessToken(ctx, baseURL, req.Config, secrets, true)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}
	token := tokRes.Token
	secretVals = append(secretVals, token)
	ctx = c.withTokenRefresher(ctx, baseURL, req.Config, secrets)

	appToken, tableID, err := c.resolveBitableTarget(ctx, baseURL, token, req.SourceURL, req.SourceTable, req.Config, secretVals...)
	if err != nil {
		return nil, errors.New(scrubSecrets(err.Error(), secretVals...))
	}

	var targetTables []feishuBitableTable
	if tableID != "" {
		// Fetch table list to obtain exact table name if available; degrade cleanly if list is restricted.
		name := tableID
		if listed, lErr := c.listBitableTables(ctx, baseURL, token, appToken, secretVals...); lErr == nil {
			for _, t := range listed {
				if t.TableID == tableID && strings.TrimSpace(t.Name) != "" {
					name = strings.TrimSpace(t.Name)
					break
				}
			}
		}
		targetTables = []feishuBitableTable{{TableID: tableID, Name: name}}
	} else {
		listed, lErr := c.listBitableTables(ctx, baseURL, token, appToken, secretVals...)
		if lErr != nil {
			return nil, errors.New(scrubSecrets(lErr.Error(), secretVals...))
		}
		if len(listed) == 0 {
			return nil, fmt.Errorf("feishu bitable app %q returned zero tables", appToken)
		}
		targetTables = listed
	}

	normOpts := NormalizeFieldOptions{
		UserIdentityMap: extractStringMapFromConfig(req.Config, "user_identity_map"),
		LinkRecordMap:   extractStringMapFromConfig(req.Config, "link_record_map"),
	}

	descriptors := make([]TableSchemaDescriptor, 0, len(targetTables))
	statsList := make([]ShadowStats, 0, len(targetTables))
	for _, tbl := range targetTables {
		rawFields, fErr := c.fetchBitableFields(ctx, baseURL, token, appToken, tbl.TableID, secretVals...)
		if fErr != nil {
			return nil, errors.New(scrubSecrets(fErr.Error(), secretVals...))
		}
		fields := make([]FieldSchemaDescriptor, 0, len(rawFields))
		primaryKeyField := ""
		cursorField := ""
		for idx, rf := range rawFields {
			fd := mapFeishuField(rf, idx)
			if fd.Primary && primaryKeyField == "" {
				primaryKeyField = fd.Key
			}
			if rf.Type == feishuFieldModifiedTime && cursorField == "" {
				cursorField = fd.Key
			}
			fields = append(fields, fd)
		}
		tblName := strings.TrimSpace(tbl.Name)
		if tblName == "" {
			tblName = tbl.TableID
		}
		// Collect lightweight shadow_stats; degrade gracefully to schema-derived counts if records/search is unavailable.
		tblStats, _ := c.collectTableShadowStats(ctx, baseURL, token, appToken, tbl.TableID, fields, defaultReconcileSampleLimit, normOpts, secretVals...)
		statsList = append(statsList, tblStats)

		descriptors = append(descriptors, TableSchemaDescriptor{
			SourceTable:     tbl.TableID,
			SourceAppID:     appToken,
			Name:            tblName,
			PrimaryKeyField: primaryKeyField,
			CursorField:     cursorField,
			Fields:          fields,
			Metadata: map[string]any{
				"app_token":    appToken,
				"table_id":     tbl.TableID,
				"revision":     tbl.Revision,
				"shadow_stats": tblStats,
			},
		})
	}

	now := c.now().UTC()
	return &DiscoverSchemaResponse{
		SourceSystem: sourceSystemFeishuBitable,
		SourceAppID:  appToken,
		Tables:       descriptors,
		ShadowStats:  aggregateShadowStats(appToken, statsList, now),
		DiscoveredAt: now,
	}, nil
}

// handleDiscoverSchemaRPC handles direct wire v2 RPC calls for `connector.discover_schema`.
// It accepts both the canonical `{principal, request}` envelope and a flat DiscoverSchemaRequest.
func (c *Connector) handleDiscoverSchemaRPC(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	var env ConnectorDiscoverSchemaParams
	if err := json.Unmarshal(params, &env); err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "invalid connector.discover_schema params: " + scrubSecrets(err.Error())}
	}
	req := env.Request
	if strings.TrimSpace(req.SourceURL) == "" && strings.TrimSpace(req.SourceTable) == "" && len(req.Config) == 0 && strings.TrimSpace(req.ConnectorID) == "" {
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: "invalid connector.discover_schema request: " + scrubSecrets(err.Error())}
		}
	}
	secretVals := collectSecretValues(mergeSecretsFromConfig(req.Config, req.Secrets))
	out, err := c.discoverSchema(ctx, req)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: scrubSecrets(err.Error(), secretVals...)}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: scrubSecrets(err.Error(), secretVals...)}
	}
	return raw, nil
}
