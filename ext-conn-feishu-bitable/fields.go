package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// IsReadOnlyFeishuFieldType reports whether a Feishu Bitable field_type is computed/system-managed
// and MUST be stripped prior to writeback (types 19, 20, 1001..1005).
func IsReadOnlyFeishuFieldType(fieldType int) bool {
	switch fieldType {
	case feishuFieldLookup,
		feishuFieldFormula,
		feishuFieldCreatedTime,
		feishuFieldModifiedTime,
		feishuFieldCreatedBy,
		feishuFieldModifiedBy,
		feishuFieldAutoNumber:
		return true
	default:
		return false
	}
}

// FeishuAttachmentItem describes a raw attachment reference returned inside a Feishu type-17 cell.
// Note: tmp_url (2h expiry) is intentionally omitted from normalized storage.
type FeishuAttachmentItem struct {
	FieldName string `json:"field_name"`
	FileToken string `json:"file_token"`
	Name      string `json:"name"`
	MimeType  string `json:"mime_type,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Extra     string `json:"extra,omitempty"`
}

// NormalizeFieldOptions carries optional mapping tables for reading Feishu records.
type NormalizeFieldOptions struct {
	// UserIdentityMap maps Feishu union_id -> FDBase user_id.
	UserIdentityMap map[string]string
	// LinkRecordMap maps Feishu record_id -> FDBase record_id.
	LinkRecordMap map[string]string
}

// WritebackFieldOptions carries optional reverse mapping tables for writing back to Feishu.
type WritebackFieldOptions struct {
	// ReverseUserIdentityMap maps FDBase user_id -> Feishu union_id.
	ReverseUserIdentityMap map[string]string
	// ReverseLinkRecordMap maps FDBase record_id -> Feishu record_id.
	ReverseLinkRecordMap map[string]string
	// UploadedAttachments maps field name -> ordered uploaded file_tokens (after stage-1 upload_all).
	UploadedAttachments map[string][]string
}

func feishuFieldTypeFromDescriptor(desc FieldSchemaDescriptor) int {
	if desc.Metadata != nil {
		switch v := desc.Metadata["feishu_field_type"].(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		}
	}
	switch strings.ToLower(strings.TrimSpace(desc.Type)) {
	case "text", "long_text":
		if desc.Metadata != nil && desc.Metadata["feishu_subtype"] == "location" {
			return feishuFieldLocation
		}
		return feishuFieldText
	case "phone":
		return feishuFieldPhone
	case "number", "integer", "currency", "percent", "rating":
		return feishuFieldNumber
	case "select", "single_select":
		return feishuFieldSingleSelect
	case "multi_select":
		return feishuFieldMultiSelect
	case "date", "datetime":
		return feishuFieldDateTime
	case "boolean", "checkbox":
		return feishuFieldCheckbox
	case "user":
		return feishuFieldUser
	case "url":
		return feishuFieldURL
	case "attachment":
		return feishuFieldAttachment
	case "link":
		if desc.Relation != nil && desc.Relation.Bidirectional {
			return feishuFieldDuplexLink
		}
		return feishuFieldSingleLink
	case "lookup":
		return feishuFieldLookup
	case "formula":
		return feishuFieldFormula
	case "created_time":
		return feishuFieldCreatedTime
	case "updated_time":
		return feishuFieldModifiedTime
	case "created_by":
		return feishuFieldCreatedBy
	case "updated_by":
		return feishuFieldModifiedBy
	case "auto_number":
		return feishuFieldAutoNumber
	case "json":
		if desc.Metadata != nil && desc.Metadata["feishu_subtype"] == "group_chat" {
			return feishuFieldGroupChat
		}
	}
	return 0
}

// NormalizeRecordFields transforms raw Feishu Bitable record fields into normalized FDBase values
// according to Chapter 6.3 and collects all attachment descriptors (never keeping 2h tmp_url).
func NormalizeRecordFields(
	rawFields map[string]any,
	schemaByName map[string]FieldSchemaDescriptor,
	opts NormalizeFieldOptions,
) (map[string]any, []FeishuAttachmentItem) {
	out := make(map[string]any, len(rawFields))
	var attachments []FeishuAttachmentItem

	for fieldName, rawVal := range rawFields {
		if rawVal == nil {
			continue
		}
		desc, hasSchema := schemaByName[fieldName]
		ft := 0
		if hasSchema {
			ft = feishuFieldTypeFromDescriptor(desc)
		}
		switch ft {
		case feishuFieldText, feishuFieldPhone:
			out[fieldName] = flattenFeishuText(rawVal)

		case feishuFieldNumber:
			if num, ok := toFloat64(rawVal); ok {
				out[fieldName] = num
			} else {
				out[fieldName] = rawVal
			}

		case feishuFieldSingleSelect:
			out[fieldName] = normalizeSingleSelect(rawVal)

		case feishuFieldMultiSelect:
			out[fieldName] = normalizeMultiSelect(rawVal)

		case feishuFieldDateTime, feishuFieldCreatedTime, feishuFieldModifiedTime:
			if iso, ok := msTimestampToISO8601UTC(rawVal); ok {
				out[fieldName] = iso
			} else {
				out[fieldName] = flattenFeishuText(rawVal)
			}

		case feishuFieldCheckbox:
			out[fieldName] = toBool(rawVal)

		case feishuFieldUser, feishuFieldCreatedBy, feishuFieldModifiedBy:
			out[fieldName] = normalizeUsers(rawVal, opts.UserIdentityMap)

		case feishuFieldURL:
			out[fieldName] = normalizeHyperlink(rawVal)

		case feishuFieldAttachment:
			items := extractFeishuAttachments(fieldName, rawVal)
			attachments = append(attachments, items...)
			// Store safe metadata placeholder without tmp_url; sync/media transfer enriches with VFS/hash.
			safeRefs := make([]map[string]any, 0, len(items))
			for _, it := range items {
				ref := map[string]any{
					"file_token": it.FileToken,
					"name":       it.Name,
					"mime_type":  it.MimeType,
					"size_bytes": it.SizeBytes,
				}
				safeRefs = append(safeRefs, ref)
			}
			out[fieldName] = safeRefs

		case feishuFieldSingleLink, feishuFieldDuplexLink:
			ids := extractLinkRecordIDs(rawVal)
			if len(opts.LinkRecordMap) > 0 {
				mapped := make([]string, 0, len(ids))
				for _, id := range ids {
					if target, ok := opts.LinkRecordMap[id]; ok && target != "" {
						mapped = append(mapped, target)
					} else {
						mapped = append(mapped, id)
					}
				}
				ids = mapped
			}
			out[fieldName] = ids

		case feishuFieldLocation:
			out[fieldName] = normalizeLocation(rawVal)

		case feishuFieldGroupChat:
			out[fieldName] = normalizeGroupChats(rawVal)

		case feishuFieldLookup, feishuFieldFormula, feishuFieldAutoNumber:
			out[fieldName] = normalizeComputedReadOnlyValue(rawVal)

		default:
			// Schema-less fallback: still flatten text segment arrays cleanly.
			if isTextSegmentArray(rawVal) {
				out[fieldName] = flattenFeishuText(rawVal)
			} else {
				out[fieldName] = rawVal
			}
		}
	}
	return out, attachments
}

// SerializeFieldsForWriteback converts normalized FDBase fields into Feishu Bitable write payload.
// All read-only fields (19, 20, 1001..1005, or ReadOnly: true) are strictly stripped and returned
// in strippedReadOnly so Feishu never rejects the entire record.
func SerializeFieldsForWriteback(
	fields map[string]any,
	schemaByName map[string]FieldSchemaDescriptor,
	opts WritebackFieldOptions,
) (map[string]any, []string, error) {
	payload := make(map[string]any, len(fields))
	var stripped []string

	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, fieldName := range keys {
		val := fields[fieldName]
		desc, hasSchema := schemaByName[fieldName]
		ft := 0
		if hasSchema {
			ft = feishuFieldTypeFromDescriptor(desc)
			if desc.ReadOnly || IsReadOnlyFeishuFieldType(ft) {
				stripped = append(stripped, fieldName)
				continue
			}
		}
		if val == nil {
			payload[fieldName] = nil
			continue
		}

		switch ft {
		case feishuFieldText, feishuFieldPhone:
			payload[fieldName] = flattenFeishuText(val)

		case feishuFieldNumber:
			num, ok := toFloat64(val)
			if !ok {
				return nil, stripped, fmt.Errorf("field %q expects numeric value, got %T", fieldName, val)
			}
			payload[fieldName] = num

		case feishuFieldSingleSelect:
			payload[fieldName] = normalizeSingleSelect(val)

		case feishuFieldMultiSelect:
			payload[fieldName] = normalizeMultiSelect(val)

		case feishuFieldDateTime:
			ms, ok := iso8601ToMsTimestamp(val)
			if !ok {
				return nil, stripped, fmt.Errorf("field %q expects ISO8601 date or 13-digit ms timestamp, got %v", fieldName, val)
			}
			payload[fieldName] = ms

		case feishuFieldCheckbox:
			payload[fieldName] = toBool(val)

		case feishuFieldUser:
			payload[fieldName] = serializeUsersForWriteback(val, opts.ReverseUserIdentityMap)

		case feishuFieldURL:
			linkObj := normalizeHyperlink(val)
			if linkObj["link"] == "" {
				return nil, stripped, fmt.Errorf("field %q requires valid http/https hyperlink", fieldName)
			}
			payload[fieldName] = linkObj

		case feishuFieldAttachment:
			tokens := opts.UploadedAttachments[fieldName]
			if len(tokens) == 0 {
				tokens = extractFileTokensForWriteback(val)
			}
			atts := make([]map[string]string, 0, len(tokens))
			for _, tok := range tokens {
				if t := strings.TrimSpace(tok); t != "" {
					atts = append(atts, map[string]string{"file_token": t})
				}
			}
			payload[fieldName] = atts

		case feishuFieldSingleLink, feishuFieldDuplexLink:
			ids := extractLinkRecordIDs(val)
			outIDs := make([]string, 0, len(ids))
			for _, id := range ids {
				if mapped, ok := opts.ReverseLinkRecordMap[id]; ok && mapped != "" {
					outIDs = append(outIDs, mapped)
				} else {
					outIDs = append(outIDs, id)
				}
			}
			payload[fieldName] = outIDs

		case feishuFieldLocation:
			payload[fieldName] = normalizeLocation(val)

		case feishuFieldGroupChat:
			payload[fieldName] = serializeGroupChatsForWriteback(val)

		default:
			payload[fieldName] = val
		}
	}

	return payload, stripped, nil
}

// ComputeFieldsChecksum returns a deterministic SHA-256 hex digest of normalized record fields
// (with canonical recursive key ordering) for conflict detection and 30s anti-loop suppression.
func ComputeFieldsChecksum(fields map[string]any) string {
	canonical := canonicalizeValue(fields)
	raw, _ := json.Marshal(canonical)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func canonicalizeValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = canonicalizeValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = canonicalizeValue(val)
		}
		return out
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	default:
		return v
	}
}

func isTextSegmentArray(v any) bool {
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return false
	}
	m, ok := arr[0].(map[string]any)
	if !ok {
		return false
	}
	_, hasText := m["text"]
	_, hasType := m["type"]
	return hasText && hasType
}

func flattenFeishuText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var b strings.Builder
		for _, item := range x {
			switch seg := item.(type) {
			case string:
				b.WriteString(seg)
			case map[string]any:
				if t, ok := seg["text"].(string); ok {
					b.WriteString(t)
				} else if n, ok := seg["name"].(string); ok {
					b.WriteString(n)
				}
			}
		}
		return b.String()
	case map[string]any:
		if t, ok := x["text"].(string); ok {
			return t
		}
		if vArr, ok := x["value"].([]any); ok {
			return flattenFeishuText(vArr)
		}
		raw, _ := json.Marshal(x)
		return string(raw)
	case float64:
		if math.Trunc(x) == x {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(v)
	}
}

func toFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		s := strings.TrimSpace(strings.TrimSuffix(x, "%"))
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	case map[string]any:
		if inner, ok := x["value"]; ok {
			return toFloat64(inner)
		}
		if inner, ok := x["amount"]; ok {
			return toFloat64(inner)
		}
	case []any:
		if len(x) == 1 {
			return toFloat64(x[0])
		}
	}
	return 0, false
}

func toBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(x))
		return err == nil && b
	case float64:
		return x != 0
	case int:
		return x != 0
	default:
		return false
	}
}

func normalizeSingleSelect(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		if n, ok := x["name"].(string); ok && strings.TrimSpace(n) != "" {
			return strings.TrimSpace(n)
		}
		if t, ok := x["text"].(string); ok {
			return strings.TrimSpace(t)
		}
	}
	return strings.TrimSpace(flattenFeishuText(v))
}

func normalizeMultiSelect(v any) []string {
	switch x := v.(type) {
	case []string:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s := normalizeSingleSelect(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		if s := strings.TrimSpace(x); s != "" {
			return []string{s}
		}
	}
	return []string{}
}

func msTimestampToISO8601UTC(v any) (string, bool) {
	if s, ok := v.(string); ok {
		st := strings.TrimSpace(s)
		if t, err := time.Parse(time.RFC3339Nano, st); err == nil {
			return formatISO8601UTC(t), true
		}
		if t, err := time.Parse("2006-01-02", st); err == nil {
			return formatISO8601UTC(t), true
		}
	}
	ms, ok := toInt64(v)
	if !ok {
		return "", false
	}
	// Accept 10-digit seconds or 13-digit milliseconds.
	var t time.Time
	if ms >= 1_000_000_000_000 || ms <= -1_000_000_000_000 {
		t = time.UnixMilli(ms).UTC()
	} else {
		t = time.Unix(ms, 0).UTC()
	}
	return formatISO8601UTC(t), true
}

func formatISO8601UTC(t time.Time) string {
	u := t.UTC()
	if u.Nanosecond() == 0 {
		return u.Format(time.RFC3339)
	}
	return u.Format("2006-01-02T15:04:05.000Z")
}

func iso8601ToMsTimestamp(v any) (int64, bool) {
	if ms, ok := toInt64(v); ok {
		if ms > -1_000_000_000_000 && ms < 1_000_000_000_000 && ms != 0 {
			return ms * 1000, true
		}
		return ms, true
	}
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	st := strings.TrimSpace(s)
	if st == "" {
		return 0, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, st); err == nil {
			return t.UTC().UnixMilli(), true
		}
	}
	return 0, false
}

func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int64(math.Round(x)), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(math.Round(f)), true
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n, true
		}
	case []any:
		if len(x) == 1 {
			return toInt64(x[0])
		}
	case map[string]any:
		if inner, ok := x["value"]; ok {
			return toInt64(inner)
		}
	}
	return 0, false
}

func normalizeUsers(v any, userMap map[string]string) []map[string]any {
	var rawList []any
	switch x := v.(type) {
	case []any:
		rawList = x
	case map[string]any:
		rawList = []any{x}
	case string:
		if s := strings.TrimSpace(x); s != "" {
			rawList = []any{map[string]any{"id": s}}
		}
	}
	out := make([]map[string]any, 0, len(rawList))
	for _, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			if s, okStr := item.(string); okStr && strings.TrimSpace(s) != "" {
				uid := strings.TrimSpace(s)
				entry := map[string]any{"union_id": uid}
				if mapped := strings.TrimSpace(userMap[uid]); mapped != "" {
					entry["user_id"] = mapped
				}
				out = append(out, entry)
			}
			continue
		}
		unionID := firstNonEmptyString(m, "union_id", "id", "open_id")
		if unionID == "" {
			continue
		}
		entry := map[string]any{"union_id": unionID}
		if mapped := strings.TrimSpace(userMap[unionID]); mapped != "" {
			entry["user_id"] = mapped
		}
		if name := firstNonEmptyString(m, "name", "en_name"); name != "" {
			entry["name"] = name
		}
		if email := firstNonEmptyString(m, "email"); email != "" {
			entry["email"] = email
		}
		out = append(out, entry)
	}
	return out
}

func serializeUsersForWriteback(v any, reverseMap map[string]string) []map[string]string {
	var items []any
	switch x := v.(type) {
	case []any:
		items = x
	case []string:
		for _, s := range x {
			items = append(items, s)
		}
	case []map[string]any:
		for _, m := range x {
			items = append(items, m)
		}
	case map[string]any:
		items = []any{x}
	case string:
		items = []any{x}
	}
	out := make([]map[string]string, 0, len(items))
	for _, item := range items {
		var id string
		switch u := item.(type) {
		case string:
			id = strings.TrimSpace(u)
		case map[string]any:
			if uid := firstNonEmptyString(u, "union_id"); uid != "" {
				id = uid
			} else if fdbUID := firstNonEmptyString(u, "user_id"); fdbUID != "" {
				id = fdbUID
			} else {
				id = firstNonEmptyString(u, "id")
			}
		case map[string]string:
			if u["union_id"] != "" {
				id = strings.TrimSpace(u["union_id"])
			} else if u["user_id"] != "" {
				id = strings.TrimSpace(u["user_id"])
			} else {
				id = strings.TrimSpace(u["id"])
			}
		}
		if id == "" {
			continue
		}
		if mapped := strings.TrimSpace(reverseMap[id]); mapped != "" {
			id = mapped
		}
		out = append(out, map[string]string{"id": id})
	}
	return out
}

func normalizeHyperlink(v any) map[string]string {
	var text, link string
	switch x := v.(type) {
	case string:
		link = sanitizeExternalLink(x)
		text = link
	case map[string]any:
		text = firstNonEmptyString(x, "text", "title")
		link = sanitizeExternalLink(firstNonEmptyString(x, "link", "url"))
	case map[string]string:
		text = strings.TrimSpace(x["text"])
		link = sanitizeExternalLink(x["link"])
	}
	if text == "" {
		text = link
	}
	return map[string]string{
		"text": text,
		"link": link,
	}
}

func extractFeishuAttachments(fieldName string, v any) []FeishuAttachmentItem {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	items := make([]FeishuAttachmentItem, 0, len(arr))
	for _, raw := range arr {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fileToken := firstNonEmptyString(m, "file_token")
		if fileToken == "" {
			continue
		}
		sizeBytes, _ := toInt64(m["size"])
		if sizeBytes < 0 {
			sizeBytes = 0
		}
		// Extract optional extra permission parameter for advanced bitable permissions;
		// explicitly ignore tmp_url so expiring 2h URLs are never persisted.
		extra := firstNonEmptyString(m, "extra")
		if extra == "" {
			if rawURL := firstNonEmptyString(m, "url"); rawURL != "" {
				if idx := strings.Index(rawURL, "extra="); idx >= 0 {
					qPart := rawURL[idx+len("extra="):]
					if amp := strings.IndexByte(qPart, '&'); amp >= 0 {
						qPart = qPart[:amp]
					}
					extra = qPart
				}
			}
		}
		items = append(items, FeishuAttachmentItem{
			FieldName: fieldName,
			FileToken: fileToken,
			Name:      sanitizeAttachmentFilename(firstNonEmptyString(m, "name")),
			MimeType:  firstNonEmptyString(m, "type", "mime_type"),
			SizeBytes: sizeBytes,
			Extra:     extra,
		})
	}
	return items
}

func extractFileTokensForWriteback(v any) []string {
	var tokens []string
	switch x := v.(type) {
	case []string:
		tokens = append(tokens, x...)
	case []any:
		for _, item := range x {
			switch it := item.(type) {
			case string:
				if t := strings.TrimSpace(it); t != "" {
					tokens = append(tokens, t)
				}
			case map[string]any:
				if t := firstNonEmptyString(it, "file_token"); t != "" {
					tokens = append(tokens, t)
				}
			}
		}
	case map[string]any:
		if t := firstNonEmptyString(x, "file_token"); t != "" {
			tokens = append(tokens, t)
		}
	}
	return tokens
}

func extractLinkRecordIDs(v any) []string {
	seen := make(map[string]struct{})
	var ids []string
	addID := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	addFromSlice := func(raw any) bool {
		switch s := raw.(type) {
		case []string:
			for _, id := range s {
				addID(id)
			}
			return true
		case []any:
			for _, item := range s {
				if id, ok := item.(string); ok {
					addID(id)
				}
			}
			return true
		}
		return false
	}
	addFromMap := func(m map[string]any) {
		foundArray := false
		// Feishu Bitable Type 18/21 records/search returns {"link_record_ids": [...]};
		// legacy/v1 payloads may return {"record_ids": [...]} or {"record_id": "..."}.
		if addFromSlice(m["link_record_ids"]) {
			foundArray = true
		}
		if addFromSlice(m["record_ids"]) {
			foundArray = true
		}
		if !foundArray {
			if rid := firstNonEmptyString(m, "record_id", "link_record_id", "id"); rid != "" {
				addID(rid)
			}
		}
	}

	switch x := v.(type) {
	case []string:
		for _, id := range x {
			addID(id)
		}
	case []map[string]any:
		for _, m := range x {
			addFromMap(m)
		}
	case []any:
		for _, item := range x {
			switch it := item.(type) {
			case string:
				addID(it)
			case map[string]any:
				addFromMap(it)
			}
		}
	case map[string]any:
		addFromMap(x)
	case string:
		addID(x)
	}
	if ids == nil {
		return []string{}
	}
	return ids
}

func normalizeLocation(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		if loc := firstNonEmptyString(x, "location"); loc != "" {
			return loc
		}
		if addr := firstNonEmptyString(x, "full_address", "address", "name"); addr != "" {
			return addr
		}
	}
	return strings.TrimSpace(flattenFeishuText(v))
}

func normalizeGroupChats(v any) []map[string]any {
	arr, ok := v.([]any)
	if !ok {
		if m, okMap := v.(map[string]any); okMap {
			arr = []any{m}
		} else {
			return []map[string]any{}
		}
	}
	out := make([]map[string]any, 0, len(arr))
	for _, raw := range arr {
		m, ok := raw.(map[string]any)
		if !ok {
			if s, okStr := raw.(string); okStr && strings.TrimSpace(s) != "" {
				out = append(out, map[string]any{"chat_id": strings.TrimSpace(s)})
			}
			continue
		}
		cid := firstNonEmptyString(m, "id", "chat_id")
		if cid == "" {
			continue
		}
		entry := map[string]any{"chat_id": cid}
		if name := firstNonEmptyString(m, "name"); name != "" {
			entry["name"] = name
		}
		out = append(out, entry)
	}
	return out
}

func serializeGroupChatsForWriteback(v any) []map[string]string {
	var rawList []any
	switch x := v.(type) {
	case []any:
		rawList = x
	case []string:
		for _, s := range x {
			rawList = append(rawList, s)
		}
	case map[string]any:
		rawList = []any{x}
	case string:
		rawList = []any{x}
	}
	out := make([]map[string]string, 0, len(rawList))
	for _, raw := range rawList {
		switch item := raw.(type) {
		case string:
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, map[string]string{"id": s})
			}
		case map[string]any:
			if cid := firstNonEmptyString(item, "chat_id", "id"); cid != "" {
				out = append(out, map[string]string{"id": cid})
			}
		}
	}
	return out
}

func normalizeComputedReadOnlyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if inner, ok := x["value"]; ok {
			if isTextSegmentArray(inner) {
				return flattenFeishuText(inner)
			}
			if arr, okArr := inner.([]any); okArr && len(arr) == 1 {
				if isTextSegmentArray(arr) {
					return flattenFeishuText(arr)
				}
				return arr[0]
			}
			return inner
		}
		return x
	case []any:
		if isTextSegmentArray(x) {
			return flattenFeishuText(x)
		}
		return x
	default:
		return v
	}
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			if s, okStr := raw.(string); okStr {
				if t := strings.TrimSpace(s); t != "" {
					return t
				}
			}
		}
	}
	return ""
}
