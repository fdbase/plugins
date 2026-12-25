package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	jiraSourceSystem       = "jira"
	defaultJiraSourceTable = "jira.issues"
	originTagPrefix        = "[fdbase-origin:"
	originTagSuffix        = "]"
)

var (
	reOriginTagMarker = regexp.MustCompile(`\[fdbase-origin:([A-Za-z0-9._:/-]+)\]`)

	canonicalStatuses = map[string]bool{
		"backlog":     true,
		"todo":        true,
		"in_progress": true,
		"in_review":   true,
		"blocked":     true,
		"done":        true,
		"cancelled":   true,
	}

	volatileChecksumKeys = map[string]bool{
		"synced_at":       true,
		"source_checksum": true,
		"sync_run_id":     true,
		"fetched_at":      true,
		"origin_tag":      true,
		"_origin_tag":     true,
		"source_etag":     true,
	}
)

type jiraIssue struct {
	ID         string         `json:"id"`
	Key        string         `json:"key"`
	Self       string         `json:"self,omitempty"`
	Fields     jiraFields     `json:"fields"`
	Properties map[string]any `json:"properties,omitempty"`
}

type jiraFields struct {
	Summary     string         `json:"summary"`
	Description any            `json:"description,omitempty"`
	Status      *jiraStatus    `json:"status,omitempty"`
	Priority    *jiraPriority  `json:"priority,omitempty"`
	IssueType   *jiraIssueType `json:"issuetype,omitempty"`
	Project     *jiraProject   `json:"project,omitempty"`
	Assignee    *jiraUser      `json:"assignee,omitempty"`
	Reporter    *jiraUser      `json:"reporter,omitempty"`
	Parent      *jiraParentRef `json:"parent,omitempty"`
	DueDate     string         `json:"duedate,omitempty"`
	Labels      []string       `json:"labels,omitempty"`
	Created     string         `json:"created,omitempty"`
	Updated     string         `json:"updated,omitempty"`
	Resolution  *jiraNamedRef  `json:"resolution,omitempty"`
	Extra       map[string]any `json:"-"`
}

// UnmarshalJSON captures both standard Jira fields and arbitrary customfield_* entries.
func (f *jiraFields) UnmarshalJSON(data []byte) error {
	type alias jiraFields
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*f = jiraFields(a)

	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err == nil {
		extra := make(map[string]any)
		for k, v := range raw {
			if strings.HasPrefix(k, "customfield_") && v != nil {
				extra[k] = v
			}
		}
		if len(extra) > 0 {
			f.Extra = extra
		}
	}
	return nil
}

type jiraStatus struct {
	ID             string              `json:"id,omitempty"`
	Name           string              `json:"name"`
	StatusCategory *jiraStatusCategory `json:"statusCategory,omitempty"`
}

type jiraStatusCategory struct {
	ID   int    `json:"id,omitempty"`
	Key  string `json:"key"`
	Name string `json:"name,omitempty"`
}

type jiraPriority struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
}

type jiraIssueType struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Subtask bool   `json:"subtask,omitempty"`
}

type jiraProject struct {
	ID   string `json:"id,omitempty"`
	Key  string `json:"key"`
	Name string `json:"name,omitempty"`
}

type jiraParentRef struct {
	ID  string `json:"id,omitempty"`
	Key string `json:"key,omitempty"`
}

type jiraNamedRef struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
}

type jiraUser struct {
	AccountID    string `json:"accountId,omitempty"`
	Key          string `json:"key,omitempty"`
	Name         string `json:"name,omitempty"`
	EmailAddress string `json:"emailAddress,omitempty"`
	DisplayName  string `json:"displayName,omitempty"`
}

type jiraComment struct {
	ID      string    `json:"id"`
	Body    any       `json:"body"`
	Author  *jiraUser `json:"author,omitempty"`
	Created string    `json:"created,omitempty"`
	Updated string    `json:"updated,omitempty"`
}

type jiraSearchResponse struct {
	StartAt       int         `json:"startAt"`
	MaxResults    int         `json:"maxResults"`
	Total         int         `json:"total"`
	IsLast        *bool       `json:"isLast,omitempty"`
	NextPageToken string      `json:"nextPageToken,omitempty"`
	Issues        []jiraIssue `json:"issues"`
}

type jiraTransition struct {
	ID     string                         `json:"id"`
	Name   string                         `json:"name"`
	To     jiraStatus                     `json:"to"`
	Fields map[string]jiraTransitionField `json:"fields,omitempty"`
}

type jiraTransitionField struct {
	Required        bool   `json:"required"`
	Name            string `json:"name,omitempty"`
	HasDefaultValue bool   `json:"hasDefaultValue,omitempty"`
}

type jiraTransitionsResponse struct {
	Transitions []jiraTransition `json:"transitions"`
}

type jiraWebhookPayload struct {
	Timestamp          int64            `json:"timestamp,omitempty"`
	WebhookEvent       string           `json:"webhookEvent"`
	IssueEventTypeName string           `json:"issue_event_type_name,omitempty"`
	OriginTag          string           `json:"origin_tag,omitempty"`
	InternalOriginTag  string           `json:"_origin_tag,omitempty"`
	Issue              *jiraIssue       `json:"issue,omitempty"`
	Comment            *jiraComment     `json:"comment,omitempty"`
	Changelog          *jiraChangelog   `json:"changelog,omitempty"`
	User               *jiraUser        `json:"user,omitempty"`
	Properties         map[string]any   `json:"properties,omitempty"`
}

type jiraChangelog struct {
	ID    string              `json:"id,omitempty"`
	Items []jiraChangelogItem `json:"items,omitempty"`
}

type jiraChangelogItem struct {
	Field      string `json:"field"`
	FromString string `json:"fromString,omitempty"`
	ToString   string `json:"toString,omitempty"`
}

func isValidCanonicalStatus(s string) bool {
	return canonicalStatuses[strings.ToLower(strings.TrimSpace(s))]
}

// mapJiraStatusToCanonical maps Jira status name + statusCategory.key to FDBase's 7 canonical statuses:
// backlog, todo, in_progress, in_review, blocked, done, cancelled.
func mapJiraStatusToCanonical(status *jiraStatus, custom map[string]string) string {
	if status == nil {
		return "todo"
	}
	rawName := strings.TrimSpace(status.Name)
	lowerName := strings.ToLower(rawName)

	// 1. Honor explicit tenant/config overrides first.
	for k, v := range custom {
		if strings.EqualFold(strings.TrimSpace(k), rawName) {
			nv := strings.ToLower(strings.TrimSpace(v))
			if isValidCanonicalStatus(nv) {
				return nv
			}
		}
	}

	// 2. Fine-grained semantic status names that Jira's 3-bucket statusCategory collapses.
	switch {
	case strings.Contains(lowerName, "cancel") ||
		strings.Contains(lowerName, "won't do") ||
		strings.Contains(lowerName, "wont do") ||
		strings.Contains(lowerName, "won't fix") ||
		strings.Contains(lowerName, "reject") ||
		strings.Contains(lowerName, "declin") ||
		strings.Contains(lowerName, "duplicate") ||
		strings.Contains(lowerName, "obsolete") ||
		strings.Contains(lowerName, "invalid") ||
		strings.Contains(lowerName, "已取消") ||
		strings.Contains(lowerName, "已拒绝") ||
		strings.Contains(lowerName, "作废"):
		return "cancelled"
	case strings.Contains(lowerName, "block") ||
		strings.Contains(lowerName, "on hold") ||
		strings.Contains(lowerName, "impediment") ||
		strings.Contains(lowerName, "stalled") ||
		strings.Contains(lowerName, "paused") ||
		strings.Contains(lowerName, "阻塞") ||
		strings.Contains(lowerName, "挂起"):
		return "blocked"
	case strings.Contains(lowerName, "review") ||
		strings.Contains(lowerName, "qa") ||
		strings.Contains(lowerName, "testing") ||
		strings.Contains(lowerName, "verif") ||
		strings.Contains(lowerName, "uat") ||
		strings.Contains(lowerName, "验收") ||
		strings.Contains(lowerName, "评审") ||
		strings.Contains(lowerName, "测试中"):
		return "in_review"
	case strings.Contains(lowerName, "backlog") ||
		strings.Contains(lowerName, "triage") ||
		strings.Contains(lowerName, "icebox") ||
		strings.Contains(lowerName, "需求池") ||
		strings.Contains(lowerName, "待排期"):
		return "backlog"
	}

	// 3. Fallback to Jira's authoritative statusCategory.key.
	if status.StatusCategory != nil {
		switch strings.ToLower(strings.TrimSpace(status.StatusCategory.Key)) {
		case "done":
			return "done"
		case "indeterminate":
			return "in_progress"
		case "new":
			return "todo"
		}
	}

	// 4. Final fallback on generic status names.
	switch {
	case strings.Contains(lowerName, "done") ||
		strings.Contains(lowerName, "closed") ||
		strings.Contains(lowerName, "resolved") ||
		strings.Contains(lowerName, "complete") ||
		strings.Contains(lowerName, "已完成"):
		return "done"
	case strings.Contains(lowerName, "progress") ||
		strings.Contains(lowerName, "doing") ||
		strings.Contains(lowerName, "active") ||
		strings.Contains(lowerName, "进行中"):
		return "in_progress"
	default:
		return "todo"
	}
}

// mapJiraPriorityToCanonical maps Jira priorities (Highest/High/Medium/Low, etc.) to P0-P3.
func mapJiraPriorityToCanonical(p *jiraPriority) string {
	if p == nil {
		return "P2"
	}
	switch strings.ToLower(strings.TrimSpace(p.Name)) {
	case "highest", "blocker", "critical", "urgent", "p0", "sev0", "sev1", "紧急", "最高":
		return "P0"
	case "high", "major", "p1", "sev2", "高":
		return "P1"
	case "medium", "normal", "moderate", "p2", "sev3", "中":
		return "P2"
	case "low", "lowest", "minor", "trivial", "p3", "sev4", "低", "最低":
		return "P3"
	default:
		return "P2"
	}
}

func mapCanonicalPriorityToJira(priority string) string {
	switch strings.ToUpper(strings.TrimSpace(priority)) {
	case "P0", "HIGHEST", "CRITICAL", "BLOCKER":
		return "Highest"
	case "P1", "HIGH":
		return "High"
	case "P2", "MEDIUM":
		return "Medium"
	case "P3", "LOW", "LOWEST":
		return "Low"
	default:
		return strings.TrimSpace(priority)
	}
}

func mapJiraIssueTypeToKind(it *jiraIssueType) string {
	if it == nil {
		return "task"
	}
	if it.Subtask {
		return "subtask"
	}
	switch strings.ToLower(strings.TrimSpace(it.Name)) {
	case "epic", "史诗":
		return "epic"
	case "story", "user story", "故事", "需求":
		return "story"
	case "bug", "defect", "incident", "problem", "缺陷", "故障":
		return "bug"
	case "sub-task", "subtask", "子任务":
		return "subtask"
	case "risk", "风险":
		return "risk"
	default:
		return "task"
	}
}

// mapJiraUserIdentity maps Jira users strictly by immutable accountId (or DC key) and verified
// enterprise emailAddress — NEVER by fuzzy display name matching.
func mapJiraUserIdentity(u *jiraUser, identityMap map[string]string) string {
	if u == nil {
		return ""
	}
	accountID := strings.TrimSpace(u.AccountID)
	key := strings.TrimSpace(u.Key)
	email := strings.ToLower(strings.TrimSpace(u.EmailAddress))

	if len(identityMap) > 0 {
		if accountID != "" {
			if mapped := strings.TrimSpace(identityMap[accountID]); mapped != "" {
				return mapped
			}
		}
		if key != "" {
			if mapped := strings.TrimSpace(identityMap[key]); mapped != "" {
				return mapped
			}
		}
		if email != "" {
			if mapped := strings.TrimSpace(identityMap[email]); mapped != "" {
				return mapped
			}
			for k, v := range identityMap {
				if strings.EqualFold(strings.TrimSpace(k), email) && strings.TrimSpace(v) != "" {
					return strings.TrimSpace(v)
				}
			}
		}
	}

	if accountID != "" {
		return "ext:jira:" + accountID
	}
	if key != "" {
		return "ext:jira:" + key
	}
	if email != "" {
		return "ext:jira:email:" + email
	}
	return ""
}

// extractJiraText converts either a plain Jira v2 string or a Jira Cloud v3 ADF document into text.
func extractJiraText(raw any) string {
	if raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return v
	case map[string]any:
		var b strings.Builder
		walkADFNode(v, &b)
		return strings.TrimSpace(b.String())
	default:
		return ""
	}
}

func walkADFNode(node map[string]any, b *strings.Builder) {
	if node == nil {
		return
	}
	nodeType, _ := node["type"].(string)
	if text, ok := node["text"].(string); ok && text != "" {
		b.WriteString(text)
	}
	if nodeType == "hardBreak" {
		b.WriteByte('\n')
	}
	if content, ok := node["content"].([]any); ok {
		for _, child := range content {
			if m, ok := child.(map[string]any); ok {
				walkADFNode(m, b)
			}
		}
	}
	switch nodeType {
	case "paragraph", "heading", "listItem", "codeBlock", "blockquote":
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
	}
}

func buildJiraDocBody(text string, cloud bool) any {
	if !cloud {
		return text
	}
	lines := strings.Split(text, "\n")
	paragraphs := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		content := []map[string]any{}
		if line != "" {
			content = append(content, map[string]any{
				"type": "text",
				"text": line,
			})
		}
		paragraphs = append(paragraphs, map[string]any{
			"type":    "paragraph",
			"content": content,
		})
	}
	return map[string]any{
		"type":    "doc",
		"version": 1,
		"content": paragraphs,
	}
}

func formatOriginTagMarker(tag string) string {
	t := strings.TrimSpace(tag)
	if t == "" {
		return ""
	}
	return originTagPrefix + t + originTagSuffix
}

func appendOriginTag(text, tag string) string {
	marker := formatOriginTagMarker(tag)
	if marker == "" {
		return text
	}
	if strings.Contains(text, marker) {
		return text
	}
	if strings.TrimSpace(text) == "" {
		return marker
	}
	return strings.TrimRight(text, "\n") + "\n\n" + marker
}

func extractOriginTagFromString(s string) string {
	if s == "" {
		return ""
	}
	m := reOriginTagMarker.FindStringSubmatch(s)
	if len(m) >= 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func extractOriginTagFromJiraWebhook(headers map[string]string, payload *jiraWebhookPayload) string {
	if hdr := headerValueCI(headers, "X-FDBase-Origin-Tag"); hdr != "" {
		return hdr
	}
	if payload == nil {
		return ""
	}
	if tag := strings.TrimSpace(payload.OriginTag); tag != "" {
		return tag
	}
	if tag := strings.TrimSpace(payload.InternalOriginTag); tag != "" {
		return tag
	}
	if payload.Properties != nil {
		if v, ok := payload.Properties["fdbase_origin_tag"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if payload.Issue != nil {
		if payload.Issue.Properties != nil {
			if v, ok := payload.Issue.Properties["fdbase_origin_tag"].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		if tag := extractOriginTagFromString(extractJiraText(payload.Issue.Fields.Description)); tag != "" {
			return tag
		}
	}
	if payload.Comment != nil {
		if tag := extractOriginTagFromString(extractJiraText(payload.Comment.Body)); tag != "" {
			return tag
		}
	}
	if payload.Changelog != nil {
		for _, item := range payload.Changelog.Items {
			if tag := extractOriginTagFromString(item.ToString); tag != "" {
				return tag
			}
		}
	}
	return ""
}

func computeJiraETag(issue jiraIssue) string {
	statusName := ""
	if issue.Fields.Status != nil {
		statusName = issue.Fields.Status.Name
	}
	priorityName := ""
	if issue.Fields.Priority != nil {
		priorityName = issue.Fields.Priority.Name
	}
	assigneeRef := ""
	if issue.Fields.Assignee != nil {
		assigneeRef = firstNonEmpty(issue.Fields.Assignee.AccountID, issue.Fields.Assignee.Key, issue.Fields.Assignee.EmailAddress)
	}
	raw := fmt.Sprintf("jira|%s|%s|%s|%s|%s|%s|%s",
		strings.TrimSpace(issue.ID),
		strings.TrimSpace(issue.Key),
		strings.TrimSpace(issue.Fields.Updated),
		strings.TrimSpace(statusName),
		strings.TrimSpace(priorityName),
		strings.TrimSpace(issue.Fields.Summary),
		assigneeRef,
	)
	sum := sha256.Sum256([]byte(raw))
	return "jira-" + hex.EncodeToString(sum[:12])
}

func computeRecordChecksum(payload map[string]any, deleted bool) string {
	norm := normalizeChecksumMap(payload, 0)
	b, err := json.Marshal(struct {
		Deleted bool           `json:"deleted"`
		Payload map[string]any `json:"payload"`
	}{
		Deleted: deleted,
		Payload: norm,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func normalizeChecksumMap(in map[string]any, depth int) map[string]any {
	out := make(map[string]any, len(in))
	if in == nil || depth > 16 {
		return out
	}
	for k, v := range in {
		if depth == 0 && volatileChecksumKeys[strings.ToLower(strings.TrimSpace(k))] {
			continue
		}
		out[k] = normalizeChecksumValue(v, depth+1)
	}
	return out
}

func normalizeChecksumValue(v any, depth int) any {
	if v == nil || depth > 16 {
		return nil
	}
	switch val := v.(type) {
	case map[string]any:
		return normalizeChecksumMap(val, depth)
	case []any:
		cp := make([]any, len(val))
		for i, item := range val {
			cp[i] = normalizeChecksumValue(item, depth+1)
		}
		return cp
	default:
		return v
	}
}

func parseJiraTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.000-0700",
		"2006-01-02T15:04:05-0700",
		"2006-01-02 15:04",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func stringMapFromConfig(cfg map[string]any, key string) map[string]string {
	out := make(map[string]string)
	if cfg == nil {
		return out
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return out
	}
	switch m := raw.(type) {
	case map[string]string:
		for k, v := range m {
			out[k] = v
		}
	case map[string]any:
		for k, v := range m {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	}
	return out
}

func stringSliceFromConfig(cfg map[string]any, key string) []string {
	if cfg == nil {
		return nil
	}
	raw, ok := cfg[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	case string:
		var out []string
		for _, part := range strings.Split(v, ",") {
			if t := strings.TrimSpace(part); t != "" {
				out = append(out, t)
			}
		}
		return out
	default:
		return nil
	}
}

func mapJiraIssueToProjectedRecord(
	issue jiraIssue,
	baseURL string,
	sourceTable string,
	now time.Time,
	cfg map[string]any,
	deleted bool,
) extsdk.ProjectedRecord {
	if strings.TrimSpace(sourceTable) == "" {
		sourceTable = defaultJiraSourceTable
	}
	sourcePK := strings.TrimSpace(issue.ID)
	if sourcePK == "" {
		sourcePK = strings.TrimSpace(issue.Key)
	}
	externalKey := strings.TrimSpace(issue.Key)

	customStatusMap := stringMapFromConfig(cfg, "status_mappings")
	identityMap := stringMapFromConfig(cfg, "identity_map")

	statusRaw := ""
	statusCategoryKey := ""
	if issue.Fields.Status != nil {
		statusRaw = strings.TrimSpace(issue.Fields.Status.Name)
		if issue.Fields.Status.StatusCategory != nil {
			statusCategoryKey = strings.TrimSpace(issue.Fields.Status.StatusCategory.Key)
		}
	}
	canonicalStatus := mapJiraStatusToCanonical(issue.Fields.Status, customStatusMap)
	priority := mapJiraPriorityToCanonical(issue.Fields.Priority)
	kind := mapJiraIssueTypeToKind(issue.Fields.IssueType)
	assigneeID := mapJiraUserIdentity(issue.Fields.Assignee, identityMap)
	reporterID := mapJiraUserIdentity(issue.Fields.Reporter, identityMap)
	description := extractJiraText(issue.Fields.Description)

	projectKey := ""
	if issue.Fields.Project != nil {
		projectKey = strings.TrimSpace(issue.Fields.Project.Key)
	}
	externalURL := ""
	if baseURL != "" && externalKey != "" {
		externalURL = strings.TrimRight(baseURL, "/") + "/browse/" + externalKey
	}

	etag := computeJiraETag(issue)
	data := map[string]any{
		"source_pk":           sourcePK,
		"external_key":        externalKey,
		"item_key":            externalKey,
		"issue_key":           externalKey,
		"title":               strings.TrimSpace(issue.Fields.Summary),
		"summary":             strings.TrimSpace(issue.Fields.Summary),
		"description_md":      description,
		"kind":                kind,
		"status_category":     canonicalStatus,
		"status_raw":          statusRaw,
		"jira_status":         statusRaw,
		"jira_status_category": statusCategoryKey,
		"priority":            priority,
		"normalized_priority": priority,
		"assignee_id":         assigneeID,
		"fdb_assignee_id":     assigneeID,
		"reporter_id":         reporterID,
		"due_date":            strings.TrimSpace(issue.Fields.DueDate),
		"board_ref":           projectKey,
		"project_key":         projectKey,
		"labels":              issue.Fields.Labels,
		"external_url":        externalURL,
		"source_system":       jiraSourceSystem,
		"source_etag":         etag,
		"created_at":          strings.TrimSpace(issue.Fields.Created),
		"updated_at":          strings.TrimSpace(issue.Fields.Updated),
	}
	if issue.Fields.Parent != nil && strings.TrimSpace(issue.Fields.Parent.ID) != "" {
		data["parent_source_pk"] = strings.TrimSpace(issue.Fields.Parent.ID)
		data["parent_external_key"] = strings.TrimSpace(issue.Fields.Parent.Key)
	}
	if issue.Fields.Resolution != nil && strings.TrimSpace(issue.Fields.Resolution.Name) != "" {
		data["resolution"] = strings.TrimSpace(issue.Fields.Resolution.Name)
	}
	if len(issue.Fields.Extra) > 0 {
		data["custom_fields"] = issue.Fields.Extra
	}

	checksum := computeRecordChecksum(data, deleted)
	return extsdk.ProjectedRecord{
		SourcePK: sourcePK,
		Data:     data,
		Deleted:  deleted,
		Lineage: extsdk.RecordLineage{
			SourceSystem:   jiraSourceSystem,
			SourceTable:    sourceTable,
			SourcePK:       sourcePK,
			SyncedAt:       now.UTC(),
			SourceChecksum: checksum,
			SourceETag:     etag,
		},
	}
}

// selectJiraTransition probes the live transitions list returned by Jira and returns the matching
// legal transition. If none matches, returns nil along with human-readable available transitions.
func selectJiraTransition(
	transitions []jiraTransition,
	transitionID string,
	targetStatus string,
	targetStatusCategory string,
	customStatusMap map[string]string,
) (*jiraTransition, []string) {
	allowed := make([]string, 0, len(transitions))
	for _, tr := range transitions {
		label := fmt.Sprintf("%s:%s->%s", tr.ID, tr.Name, tr.To.Name)
		allowed = append(allowed, label)
	}

	wantID := strings.TrimSpace(transitionID)
	wantStatus := strings.TrimSpace(targetStatus)
	wantCat := strings.ToLower(strings.TrimSpace(targetStatusCategory))

	// 1. Exact transition ID match.
	if wantID != "" {
		for i := range transitions {
			if strings.TrimSpace(transitions[i].ID) == wantID {
				return &transitions[i], allowed
			}
		}
		return nil, allowed
	}

	// 2. Exact target status name or transition name match (case-insensitive).
	if wantStatus != "" {
		for i := range transitions {
			if strings.EqualFold(strings.TrimSpace(transitions[i].To.Name), wantStatus) ||
				strings.EqualFold(strings.TrimSpace(transitions[i].Name), wantStatus) {
				return &transitions[i], allowed
			}
		}
		if wantCat == "" {
			return nil, allowed
		}
	}

	// 3. Canonical status_category match against transition target status.
	if wantCat != "" && isValidCanonicalStatus(wantCat) {
		for i := range transitions {
			trStatus := transitions[i].To
			if mapJiraStatusToCanonical(&trStatus, customStatusMap) == wantCat {
				return &transitions[i], allowed
			}
		}
	}

	return nil, allowed
}

// validateRequiredTransitionFields returns sorted field keys required by Jira for a transition
// that are missing from providedFields (ignoring fields with default values).
func validateRequiredTransitionFields(tr jiraTransition, providedFields map[string]any) []string {
	var missing []string
	for fieldKey, spec := range tr.Fields {
		if !spec.Required || spec.HasDefaultValue {
			continue
		}
		if providedFields == nil {
			missing = append(missing, fieldKey)
			continue
		}
		val, exists := providedFields[fieldKey]
		if !exists || val == nil {
			missing = append(missing, fieldKey)
			continue
		}
		if s, ok := val.(string); ok && strings.TrimSpace(s) == "" {
			missing = append(missing, fieldKey)
		}
	}
	sort.Strings(missing)
	return missing
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
