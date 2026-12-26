package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	linearSourceSystem     = "linear"
	defaultLinearTable     = "linear.issues"
	defaultLinearCommTable = "linear.comments"
)

type linearState struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // "triage" | "backlog" | "unstarted" | "started" | "completed" | "canceled"
}

type linearUser struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

type linearCycle struct {
	ID       string `json:"id"`
	Number   int    `json:"number"`
	Name     string `json:"name,omitempty"`
	StartsAt string `json:"startsAt,omitempty"`
	EndsAt   string `json:"endsAt,omitempty"`
}

type linearTeam struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Name string `json:"name,omitempty"`
}

type linearLabel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type linearLabelConnection struct {
	Nodes []linearLabel `json:"nodes"`
}

type linearIssue struct {
	ID          string                 `json:"id"`
	Identifier  string                 `json:"identifier"`
	Title       string                 `json:"title"`
	Description string                 `json:"description,omitempty"`
	Priority    int                    `json:"priority"` // 0=No priority, 1=Urgent, 2=High, 3=Medium, 4=Low
	DueDate     string                 `json:"dueDate,omitempty"`
	Estimate    *float64               `json:"estimate,omitempty"`
	URL         string                 `json:"url,omitempty"`
	UpdatedAt   string                 `json:"updatedAt"`
	CreatedAt   string                 `json:"createdAt,omitempty"`
	ArchivedAt  string                 `json:"archivedAt,omitempty"`
	Trashed     bool                   `json:"trashed,omitempty"`
	State       *linearState           `json:"state,omitempty"`
	Assignee    *linearUser            `json:"assignee,omitempty"`
	Creator     *linearUser            `json:"creator,omitempty"`
	Cycle       *linearCycle           `json:"cycle,omitempty"`
	Team        *linearTeam            `json:"team,omitempty"`
	Labels      *linearLabelConnection `json:"labels,omitempty"`
	// Webhook payloads may flatten assigneeId/cycleId/teamId/stateId in addition to nested objects.
	AssigneeID string `json:"assigneeId,omitempty"`
	CycleID    string `json:"cycleId,omitempty"`
	TeamID     string `json:"teamId,omitempty"`
	StateID    string `json:"stateId,omitempty"`
}

type linearComment struct {
	ID        string      `json:"id"`
	Body      string      `json:"body"`
	IssueID   string      `json:"issueId,omitempty"`
	URL       string      `json:"url,omitempty"`
	CreatedAt string      `json:"createdAt,omitempty"`
	UpdatedAt string      `json:"updatedAt,omitempty"`
	User      *linearUser `json:"user,omitempty"`
	UserID    string      `json:"userId,omitempty"`
	Issue     *struct {
		ID         string `json:"id"`
		Identifier string `json:"identifier"`
	} `json:"issue,omitempty"`
}

type linearWebhookEnvelope struct {
	Action           string          `json:"action"` // "create" | "update" | "remove"
	Type             string          `json:"type"`   // "Issue" | "Comment" | ...
	WebhookID        string          `json:"webhookId,omitempty"`
	WebhookTimestamp int64           `json:"webhookTimestamp"`
	OrganizationID   string          `json:"organizationId,omitempty"`
	Data             json.RawMessage `json:"data"`
}

func linearIssueETag(sourcePK, updatedAt string) string {
	return fmt.Sprintf(`W/"linear:%s:%s"`, strings.TrimSpace(sourcePK), strings.TrimSpace(updatedAt))
}

// linearStateToCanonical maps Linear workflow state type + name into FDBase's 7 canonical categories:
// backlog, todo, in_progress, in_review, blocked, done, cancelled.
func linearStateToCanonical(st *linearState) (category string, raw string) {
	if st == nil {
		return "todo", ""
	}
	stType := strings.ToLower(strings.TrimSpace(st.Type))
	stName := strings.TrimSpace(st.Name)
	lowerName := strings.ToLower(stName)
	raw = stName
	if raw == "" {
		raw = stType
	}

	switch stType {
	case "triage", "backlog":
		return "backlog", raw
	case "unstarted":
		return "todo", raw
	case "started":
		if strings.Contains(lowerName, "block") || strings.Contains(lowerName, "hold") {
			return "blocked", raw
		}
		if strings.Contains(lowerName, "review") || strings.Contains(lowerName, "qa") {
			return "in_review", raw
		}
		return "in_progress", raw
	case "completed":
		return "done", raw
	case "canceled", "cancelled":
		return "cancelled", raw
	default:
		if strings.Contains(lowerName, "block") {
			return "blocked", raw
		}
		if strings.Contains(lowerName, "review") {
			return "in_review", raw
		}
		if strings.Contains(lowerName, "progress") {
			return "in_progress", raw
		}
		if strings.Contains(lowerName, "done") || strings.Contains(lowerName, "complete") {
			return "done", raw
		}
		if strings.Contains(lowerName, "cancel") {
			return "cancelled", raw
		}
		if strings.Contains(lowerName, "backlog") || strings.Contains(lowerName, "triage") {
			return "backlog", raw
		}
		return "todo", raw
	}
}

// canonicalStatusToLinearStateType maps FDBase 7 canonical statuses into Linear's state.type.
func canonicalStatusToLinearStateType(statusCategory string) string {
	switch strings.ToLower(strings.TrimSpace(statusCategory)) {
	case "backlog":
		return "backlog"
	case "todo":
		return "unstarted"
	case "in_progress", "in_review", "blocked":
		return "started"
	case "done":
		return "completed"
	case "cancelled", "canceled":
		return "canceled"
	default:
		return "unstarted"
	}
}

// linearPriorityToCanonical maps Linear numeric priority (1=Urgent..4=Low, 0=None) to P0..P3.
func linearPriorityToCanonical(p int) string {
	switch p {
	case 1:
		return "P0"
	case 2:
		return "P1"
	case 3:
		return "P2"
	case 4:
		return "P3"
	default:
		return "P2"
	}
}

// canonicalPriorityToLinear maps FDBase P0..P3 to Linear numeric priority 1..4.
func canonicalPriorityToLinear(priority string) (int, bool) {
	switch strings.ToUpper(strings.TrimSpace(priority)) {
	case "P0":
		return 1, true
	case "P1":
		return 2, true
	case "P2":
		return 3, true
	case "P3":
		return 4, true
	default:
		return 0, false
	}
}

func mapLinearIdentity(u *linearUser, fallbackID string) (identity string, email string) {
	if u != nil {
		if em := strings.ToLower(strings.TrimSpace(u.Email)); em != "" {
			return "email:" + em, em
		}
		if id := strings.TrimSpace(u.ID); id != "" {
			return "ext:linear:" + id, ""
		}
	}
	if id := strings.TrimSpace(fallbackID); id != "" {
		return "ext:linear:" + id, ""
	}
	return "", ""
}

func normalizeDateOnly(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 10 {
		if _, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return s[:10]
		}
	}
	return ""
}

func configString(cfg map[string]any, keys ...string) string {
	if cfg == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := cfg[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func mapLinearIssueToProjectedRecord(
	issue linearIssue,
	sourceTable string,
	cfg map[string]any,
	now time.Time,
	deleted bool,
) extsdk.ProjectedRecord {
	sourcePK := strings.TrimSpace(issue.ID)
	if sourceTable == "" {
		sourceTable = defaultLinearTable
	}
	statusCategory, statusRaw := linearStateToCanonical(issue.State)
	priority := linearPriorityToCanonical(issue.Priority)
	assigneeID, assigneeEmail := mapLinearIdentity(issue.Assignee, issue.AssigneeID)

	var labelNames []string
	if issue.Labels != nil {
		for _, lb := range issue.Labels.Nodes {
			if name := strings.TrimSpace(lb.Name); name != "" {
				labelNames = append(labelNames, name)
			}
		}
		sort.Strings(labelNames)
	}

	customFields := map[string]any{
		"linear_priority_raw": issue.Priority,
	}
	if issue.URL != "" {
		customFields["url"] = issue.URL
	}
	if issue.Estimate != nil {
		customFields["estimate"] = *issue.Estimate
	}
	if issue.State != nil {
		customFields["state_id"] = issue.State.ID
		customFields["state_type"] = issue.State.Type
	} else if issue.StateID != "" {
		customFields["state_id"] = issue.StateID
	}
	if issue.Cycle != nil {
		customFields["cycle"] = map[string]any{
			"id":        issue.Cycle.ID,
			"number":    issue.Cycle.Number,
			"name":      issue.Cycle.Name,
			"starts_at": issue.Cycle.StartsAt,
			"ends_at":   issue.Cycle.EndsAt,
		}
	} else if issue.CycleID != "" {
		customFields["cycle_id"] = issue.CycleID
	}
	if issue.Team != nil {
		customFields["team"] = map[string]any{
			"id":   issue.Team.ID,
			"key":  issue.Team.Key,
			"name": issue.Team.Name,
		}
	} else if issue.TeamID != "" {
		customFields["team_id"] = issue.TeamID
	}
	if assigneeEmail != "" {
		customFields["assignee_email"] = assigneeEmail
	}
	if len(labelNames) > 0 {
		customFields["labels"] = labelNames
	}

	boardRef := configString(cfg, "board_ref")
	if boardRef == "" {
		if issue.Team != nil && strings.TrimSpace(issue.Team.Key) != "" {
			boardRef = strings.TrimSpace(issue.Team.Key)
		} else if issue.TeamID != "" {
			boardRef = issue.TeamID
		}
	}
	contextURI := configString(cfg, "context_project_uri")
	itemKey := strings.TrimSpace(issue.Identifier)
	if itemKey == "" {
		itemKey = sourcePK
	}
	etag := linearIssueETag(sourcePK, issue.UpdatedAt)

	cycleID := strings.TrimSpace(issue.CycleID)
	if issue.Cycle != nil && strings.TrimSpace(issue.Cycle.ID) != "" {
		cycleID = strings.TrimSpace(issue.Cycle.ID)
	}

	data := map[string]any{
		"item_key":            itemKey,
		"title":               issue.Title,
		"description_md":      issue.Description,
		"status_category":     statusCategory,
		"status_raw":          statusRaw,
		"priority":            priority,
		"assignee_id":         assigneeID,
		"cycle_id":            cycleID,
		"due_date":            normalizeDateOnly(issue.DueDate),
		"board_ref":           boardRef,
		"source_system":       linearSourceSystem,
		"source_pk":           sourcePK,
		"source_etag":         etag,
		"context_project_uri": contextURI,
		"external_url":        issue.URL,
		"updated_at":          issue.UpdatedAt,
		"custom_fields":       customFields,
	}
	if len(labelNames) > 0 {
		data["labels"] = labelNames
	}

	isDeleted := deleted || issue.Trashed || strings.TrimSpace(issue.ArchivedAt) != ""
	return extsdk.ProjectedRecord{
		SourcePK: sourcePK,
		Data:     data,
		Deleted:  isDeleted,
		Lineage: extsdk.RecordLineage{
			SourceSystem:   linearSourceSystem,
			SourceTable:    sourceTable,
			SourcePK:       sourcePK,
			SyncedAt:       now.UTC(),
			SourceChecksum: computeRecordChecksum(data),
			SourceETag:     etag,
		},
	}
}

func mapLinearCommentToProjectedRecord(
	comment linearComment,
	sourceTable string,
	now time.Time,
	deleted bool,
) extsdk.ProjectedRecord {
	sourcePK := strings.TrimSpace(comment.ID)
	if sourceTable == "" {
		sourceTable = defaultLinearCommTable
	}
	authorID, authorEmail := mapLinearIdentity(comment.User, comment.UserID)
	issueID := strings.TrimSpace(comment.IssueID)
	itemKey := ""
	if comment.Issue != nil {
		if issueID == "" {
			issueID = strings.TrimSpace(comment.Issue.ID)
		}
		itemKey = strings.TrimSpace(comment.Issue.Identifier)
	}
	updatedAt := strings.TrimSpace(comment.UpdatedAt)
	if updatedAt == "" {
		updatedAt = strings.TrimSpace(comment.CreatedAt)
	}
	etag := fmt.Sprintf(`W/"linear-comment:%s:%s"`, sourcePK, updatedAt)

	customFields := map[string]any{}
	if comment.URL != "" {
		customFields["url"] = comment.URL
	}
	if authorEmail != "" {
		customFields["author_email"] = authorEmail
	}

	data := map[string]any{
		"record_kind":       "comment",
		"source_comment_id": sourcePK,
		"issue_source_pk":   issueID,
		"item_key":          itemKey,
		"author_id":         authorID,
		"body_md":           comment.Body,
		"source_system":     linearSourceSystem,
		"source_pk":         sourcePK,
		"source_etag":       etag,
		"updated_at":        updatedAt,
		"custom_fields":     customFields,
	}

	return extsdk.ProjectedRecord{
		SourcePK: sourcePK,
		Data:     data,
		Deleted:  deleted,
		Lineage: extsdk.RecordLineage{
			SourceSystem:   linearSourceSystem,
			SourceTable:    sourceTable,
			SourcePK:       sourcePK,
			SyncedAt:       now.UTC(),
			SourceChecksum: computeRecordChecksum(data),
			SourceETag:     etag,
		},
	}
}

func linearIssueCanonicalFields(issue linearIssue, useStatusCategory bool) map[string]any {
	stateVal := strings.TrimSpace(issue.StateID)
	if issue.State != nil && strings.TrimSpace(issue.State.ID) != "" {
		stateVal = strings.TrimSpace(issue.State.ID)
	}
	if useStatusCategory || stateVal == "" {
		if issue.State != nil {
			cat, _ := linearStateToCanonical(issue.State)
			stateVal = "cat:" + cat
		}
	}

	assigneeVal := strings.TrimSpace(issue.AssigneeID)
	if issue.Assignee != nil && strings.TrimSpace(issue.Assignee.ID) != "" {
		assigneeVal = strings.TrimSpace(issue.Assignee.ID)
	}

	cycleVal := strings.TrimSpace(issue.CycleID)
	if issue.Cycle != nil && strings.TrimSpace(issue.Cycle.ID) != "" {
		cycleVal = strings.TrimSpace(issue.Cycle.ID)
	}

	labels := make([]string, 0)
	if issue.Labels != nil {
		for _, lb := range issue.Labels.Nodes {
			if name := strings.TrimSpace(lb.Name); name != "" {
				labels = append(labels, name)
			}
		}
		sort.Strings(labels)
	}

	return map[string]any{
		"title":       strings.TrimSpace(issue.Title),
		"description": strings.TrimSpace(issue.Description),
		"priority":    issue.Priority,
		"due_date":    normalizeDateOnly(issue.DueDate),
		"state":       stateVal,
		"assignee":    assigneeVal,
		"cycle_id":    cycleVal,
		"labels":      labels,
	}
}

func computeLinearIssueLoopHashes(issue linearIssue) []string {
	hPrimary := computeRecordChecksum(linearIssueCanonicalFields(issue, false))
	out := []string{hPrimary}
	if issue.State != nil {
		hCat := computeRecordChecksum(linearIssueCanonicalFields(issue, true))
		if hCat != "" && hCat != hPrimary {
			out = append(out, hCat)
		}
	}
	return out
}

func computeLinearCommentLoopHash(body string) string {
	return computeRecordChecksum(map[string]any{
		"body": strings.TrimSpace(body),
	})
}
