package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	githubSourceSystem     = "github"
	defaultGitHubTable     = "github.issues"
	defaultGitHubCommTable = "github.comments"
)

type githubUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Email string `json:"email,omitempty"`
	Name  string `json:"name,omitempty"`
}

type githubLabel struct {
	ID   int64  `json:"id,omitempty"`
	Name string `json:"name"`
}

type githubMilestone struct {
	ID     int64  `json:"id,omitempty"`
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state,omitempty"`
	DueOn  string `json:"due_on,omitempty"`
}

type githubIssue struct {
	ID          int64            `json:"id"`
	NodeID      string           `json:"node_id"`
	Number      int              `json:"number"`
	Title       string           `json:"title"`
	Body        string           `json:"body"`
	State       string           `json:"state"`        // "open" | "closed"
	StateReason string           `json:"state_reason"` // "completed" | "not_planned" | "reopened"
	HTMLURL     string           `json:"html_url"`
	User        *githubUser      `json:"user,omitempty"`
	Assignee    *githubUser      `json:"assignee,omitempty"`
	Assignees   []githubUser     `json:"assignees,omitempty"`
	Labels      []githubLabel    `json:"labels,omitempty"`
	Milestone   *githubMilestone `json:"milestone,omitempty"`
	PullRequest map[string]any   `json:"pull_request,omitempty"`
	CreatedAt   string           `json:"created_at"`
	UpdatedAt   string           `json:"updated_at"`
	ClosedAt    string           `json:"closed_at,omitempty"`
}

type githubComment struct {
	ID        int64       `json:"id"`
	NodeID    string      `json:"node_id"`
	Body      string      `json:"body"`
	HTMLURL   string      `json:"html_url"`
	User      *githubUser `json:"user,omitempty"`
	CreatedAt string      `json:"created_at"`
	UpdatedAt string      `json:"updated_at"`
}

type githubRepository struct {
	FullName string `json:"full_name"`
	Name     string `json:"name"`
	Owner    *struct {
		Login string `json:"login"`
	} `json:"owner,omitempty"`
}

type githubWebhookPayload struct {
	Action     string            `json:"action"`
	Issue      *githubIssue      `json:"issue,omitempty"`
	Comment    *githubComment    `json:"comment,omitempty"`
	Repository *githubRepository `json:"repository,omitempty"`
}

// githubImmutablePK returns the immutable source_pk for a GitHub issue (preferring GraphQL node_id,
// falling back to numeric id; never using the mutable issue number).
func githubImmutablePK(nodeID string, numericID int64) string {
	if s := strings.TrimSpace(nodeID); s != "" {
		return s
	}
	if numericID > 0 {
		return strconv.FormatInt(numericID, 10)
	}
	return ""
}

func githubIssueETag(httpETag, sourcePK, updatedAt string) string {
	if et := strings.TrimSpace(httpETag); et != "" {
		return et
	}
	return fmt.Sprintf(`W/"github:%s:%s"`, sourcePK, strings.TrimSpace(updatedAt))
}

func isSyntheticGitHubETag(etag string) bool {
	et := strings.TrimSpace(etag)
	return strings.HasPrefix(et, `W/"github:`) ||
		strings.HasPrefix(et, `"github:`) ||
		strings.HasPrefix(et, `W/"github-comment:`) ||
		strings.HasPrefix(et, `W/"github-project-item:`)
}

func githubLabelNames(labels []githubLabel) []string {
	if len(labels) == 0 {
		return nil
	}
	out := make([]string, 0, len(labels))
	seen := make(map[string]struct{}, len(labels))
	for _, lb := range labels {
		name := strings.TrimSpace(lb.Name)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

// githubStatusToCanonical maps GitHub issue state + state_reason + labels into FDBase's
// 7 canonical status categories (backlog, todo, in_progress, in_review, blocked, done, cancelled).
func githubStatusToCanonical(state, stateReason string, labels []string) (category string, raw string) {
	st := strings.ToLower(strings.TrimSpace(state))
	sr := strings.ToLower(strings.TrimSpace(stateReason))

	lowerLabels := make(map[string]struct{}, len(labels))
	for _, lb := range labels {
		lowerLabels[strings.ToLower(strings.TrimSpace(lb))] = struct{}{}
	}
	hasAny := func(keys ...string) (string, bool) {
		for _, k := range keys {
			if _, ok := lowerLabels[k]; ok {
				return k, true
			}
		}
		return "", false
	}

	if st == "closed" {
		if sr == "not_planned" {
			return "cancelled", "closed:not_planned"
		}
		if matched, ok := hasAny("status:cancelled", "status:canceled", "cancelled", "canceled", "wontfix", "duplicate", "invalid"); ok {
			return "cancelled", "closed:" + matched
		}
		if sr != "" {
			return "done", "closed:" + sr
		}
		return "done", "closed"
	}

	if matched, ok := hasAny("status:blocked", "blocked", "on-hold", "on_hold"); ok {
		return "blocked", "open:" + matched
	}
	if matched, ok := hasAny("status:in_review", "status:in-review", "in_review", "in-review", "needs-review", "review"); ok {
		return "in_review", "open:" + matched
	}
	if matched, ok := hasAny("status:in_progress", "status:in-progress", "in_progress", "in-progress", "wip", "doing"); ok {
		return "in_progress", "open:" + matched
	}
	if matched, ok := hasAny("status:backlog", "backlog", "triage", "icebox"); ok {
		return "backlog", "open:" + matched
	}
	if matched, ok := hasAny("status:todo", "todo", "ready", "to-do"); ok {
		return "todo", "open:" + matched
	}
	if st == "" {
		st = "open"
	}
	return "todo", st
}

// canonicalStatusToGitHub translates a canonical FDBase status_category into GitHub state,
// state_reason, and updated status:* label while preserving unrelated labels.
func canonicalStatusToGitHub(statusCategory string, existingLabels []string) (state, stateReason string, labels []string) {
	cat := strings.ToLower(strings.TrimSpace(statusCategory))
	filtered := make([]string, 0, len(existingLabels)+1)
	for _, lb := range existingLabels {
		trimmed := strings.TrimSpace(lb)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "status:") ||
			lower == "in-progress" || lower == "in_progress" ||
			lower == "in-review" || lower == "in_review" ||
			lower == "blocked" || lower == "backlog" || lower == "todo" {
			continue
		}
		filtered = append(filtered, trimmed)
	}

	switch cat {
	case "done":
		return "closed", "completed", filtered
	case "cancelled", "canceled":
		return "closed", "not_planned", append(filtered, "status:cancelled")
	case "backlog":
		return "open", "reopened", append(filtered, "status:backlog")
	case "in_progress":
		return "open", "reopened", append(filtered, "status:in_progress")
	case "in_review":
		return "open", "reopened", append(filtered, "status:in_review")
	case "blocked":
		return "open", "reopened", append(filtered, "status:blocked")
	case "todo":
		return "open", "reopened", append(filtered, "status:todo")
	default:
		return "open", "", filtered
	}
}

// githubPriorityToCanonical maps GitHub priority labels to FDBase canonical priority (P0..P3).
func githubPriorityToCanonical(labels []string) string {
	for _, raw := range labels {
		lb := strings.ToLower(strings.TrimSpace(raw))
		switch lb {
		case "p0", "priority:p0", "priority:critical", "priority:urgent", "critical", "urgent", "sev0", "sev1":
			return "P0"
		case "p1", "priority:p1", "priority:high", "high", "sev2":
			return "P1"
		case "p2", "priority:p2", "priority:medium", "priority:normal", "medium":
			return "P2"
		case "p3", "priority:p3", "priority:low", "low", "minor":
			return "P3"
		}
	}
	return "P2"
}

func applyCanonicalPriorityLabel(labels []string, priority string) []string {
	norm := strings.ToUpper(strings.TrimSpace(priority))
	switch norm {
	case "P0", "P1", "P2", "P3":
	default:
		return labels
	}
	out := make([]string, 0, len(labels)+1)
	for _, lb := range labels {
		trimmed := strings.TrimSpace(lb)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "priority:") || lower == "p0" || lower == "p1" || lower == "p2" || lower == "p3" {
			continue
		}
		out = append(out, trimmed)
	}
	return append(out, "priority:"+norm)
}

// mapGitHubIdentity resolves a GitHub user to a verified email identity if available
// (or mapped via config email_map), falling back to `ext:github:<login>`.
func mapGitHubIdentity(u *githubUser, cfg map[string]any) (identity string, email string) {
	if u == nil {
		return "", ""
	}
	login := strings.TrimSpace(u.Login)
	em := strings.ToLower(strings.TrimSpace(u.Email))
	if em == "" && login != "" && cfg != nil {
		if rawMap, ok := cfg["email_map"].(map[string]any); ok {
			if mapped, ok := rawMap[login].(string); ok {
				em = strings.ToLower(strings.TrimSpace(mapped))
			}
		}
	}
	if em != "" {
		return "email:" + em, em
	}
	if login != "" {
		return "ext:github:" + login, ""
	}
	if u.ID > 0 {
		return fmt.Sprintf("ext:github:%d", u.ID), ""
	}
	return "", ""
}

func extractDueDate(rawISO string) string {
	s := strings.TrimSpace(rawISO)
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

func configBool(cfg map[string]any, key string) bool {
	if cfg == nil {
		return false
	}
	b, _ := cfg[key].(bool)
	return b
}

func mapGitHubIssueToProjectedRecord(
	issue githubIssue,
	owner, repo, sourceTable, httpETag string,
	cfg map[string]any,
	now time.Time,
	deleted bool,
) extsdk.ProjectedRecord {
	sourcePK := githubImmutablePK(issue.NodeID, issue.ID)
	if sourceTable == "" {
		sourceTable = defaultGitHubTable
	}
	labels := githubLabelNames(issue.Labels)
	sort.Strings(labels)

	statusCategory, statusRaw := githubStatusToCanonical(issue.State, issue.StateReason, labels)
	priority := githubPriorityToCanonical(labels)

	primaryAssignee := issue.Assignee
	if primaryAssignee == nil && len(issue.Assignees) > 0 {
		primaryAssignee = &issue.Assignees[0]
	}
	assigneeID, assigneeEmail := mapGitHubIdentity(primaryAssignee, cfg)
	reporterID, _ := mapGitHubIdentity(issue.User, cfg)

	itemKey := fmt.Sprintf("#%d", issue.Number)
	if owner != "" && repo != "" {
		itemKey = fmt.Sprintf("%s/%s#%d", owner, repo, issue.Number)
	}

	dueDate := ""
	customFields := map[string]any{
		"github_id":       issue.ID,
		"github_node_id":  issue.NodeID,
		"issue_number":    issue.Number,
		"repository":      strings.Trim(owner+"/"+repo, "/"),
		"state":           issue.State,
		"is_pull_request": issue.PullRequest != nil,
	}
	if issue.StateReason != "" {
		customFields["state_reason"] = issue.StateReason
	}
	if issue.HTMLURL != "" {
		customFields["html_url"] = issue.HTMLURL
	}
	if len(labels) > 0 {
		customFields["labels"] = labels
	}
	if issue.Milestone != nil {
		dueDate = extractDueDate(issue.Milestone.DueOn)
		customFields["milestone"] = map[string]any{
			"number": issue.Milestone.Number,
			"title":  issue.Milestone.Title,
			"state":  issue.Milestone.State,
			"due_on": issue.Milestone.DueOn,
		}
	}
	if len(issue.Assignees) > 0 {
		logins := make([]string, 0, len(issue.Assignees))
		for _, a := range issue.Assignees {
			if l := strings.TrimSpace(a.Login); l != "" {
				logins = append(logins, l)
			}
		}
		if len(logins) > 0 {
			customFields["assignee_logins"] = logins
		}
	}
	if assigneeEmail != "" {
		customFields["assignee_email"] = assigneeEmail
	}
	if reporterID != "" {
		customFields["reporter_id"] = reporterID
	}

	etag := githubIssueETag(httpETag, sourcePK, issue.UpdatedAt)
	boardRef := configString(cfg, "board_ref")
	if boardRef == "" && owner != "" && repo != "" {
		boardRef = owner + "/" + repo
	}
	contextURI := configString(cfg, "context_project_uri")

	data := map[string]any{
		"item_key":            itemKey,
		"title":               issue.Title,
		"description_md":      issue.Body,
		"status_category":     statusCategory,
		"status_raw":          statusRaw,
		"priority":            priority,
		"assignee_id":         assigneeID,
		"due_date":            dueDate,
		"board_ref":           boardRef,
		"source_system":       githubSourceSystem,
		"source_pk":           sourcePK,
		"source_etag":         etag,
		"context_project_uri": contextURI,
		"is_pull_request":     issue.PullRequest != nil,
		"external_url":        issue.HTMLURL,
		"updated_at":          issue.UpdatedAt,
		"custom_fields":       customFields,
	}
	if len(labels) > 0 {
		data["labels"] = labels
	}

	checksum := computeRecordChecksum(data)
	return extsdk.ProjectedRecord{
		SourcePK: sourcePK,
		Data:     data,
		Deleted:  deleted,
		Lineage: extsdk.RecordLineage{
			SourceSystem:   githubSourceSystem,
			SourceTable:    sourceTable,
			SourcePK:       sourcePK,
			SyncedAt:       now.UTC(),
			SourceChecksum: checksum,
			SourceETag:     etag,
		},
	}
}

func mapGitHubCommentToProjectedRecord(
	comment githubComment,
	issue *githubIssue,
	owner, repo, sourceTable string,
	cfg map[string]any,
	now time.Time,
	deleted bool,
) extsdk.ProjectedRecord {
	sourcePK := githubImmutablePK(comment.NodeID, comment.ID)
	if sourceTable == "" {
		sourceTable = defaultGitHubCommTable
	}
	authorID, authorEmail := mapGitHubIdentity(comment.User, cfg)
	issuePK := ""
	issueKey := ""
	if issue != nil {
		issuePK = githubImmutablePK(issue.NodeID, issue.ID)
		if owner != "" && repo != "" {
			issueKey = fmt.Sprintf("%s/%s#%d", owner, repo, issue.Number)
		} else {
			issueKey = fmt.Sprintf("#%d", issue.Number)
		}
	}
	etag := fmt.Sprintf(`W/"github-comment:%s:%s"`, sourcePK, strings.TrimSpace(comment.UpdatedAt))

	customFields := map[string]any{
		"github_comment_id": comment.ID,
		"html_url":          comment.HTMLURL,
		"repository":        strings.Trim(owner+"/"+repo, "/"),
	}
	if authorEmail != "" {
		customFields["author_email"] = authorEmail
	}
	if issueKey != "" {
		customFields["issue_key"] = issueKey
	}

	data := map[string]any{
		"record_kind":       "comment",
		"source_comment_id": sourcePK,
		"issue_source_pk":   issuePK,
		"item_key":          issueKey,
		"author_id":         authorID,
		"body_md":           comment.Body,
		"source_system":     githubSourceSystem,
		"source_pk":         sourcePK,
		"source_etag":       etag,
		"updated_at":        comment.UpdatedAt,
		"custom_fields":     customFields,
	}

	return extsdk.ProjectedRecord{
		SourcePK: sourcePK,
		Data:     data,
		Deleted:  deleted,
		Lineage: extsdk.RecordLineage{
			SourceSystem:   githubSourceSystem,
			SourceTable:    sourceTable,
			SourcePK:       sourcePK,
			SyncedAt:       now.UTC(),
			SourceChecksum: computeRecordChecksum(data),
			SourceETag:     etag,
		},
	}
}

func computeGitHubIssueLoopHash(issue githubIssue) string {
	labels := githubLabelNames(issue.Labels)
	if labels == nil {
		labels = []string{}
	}
	sort.Strings(labels)

	assigneeSet := make(map[string]struct{})
	if issue.Assignee != nil {
		if l := strings.ToLower(strings.TrimSpace(issue.Assignee.Login)); l != "" {
			assigneeSet[l] = struct{}{}
		}
	}
	for _, a := range issue.Assignees {
		if l := strings.ToLower(strings.TrimSpace(a.Login)); l != "" {
			assigneeSet[l] = struct{}{}
		}
	}
	assignees := make([]string, 0, len(assigneeSet))
	for l := range assigneeSet {
		assignees = append(assignees, l)
	}
	sort.Strings(assignees)

	milestoneNum := 0
	if issue.Milestone != nil {
		milestoneNum = issue.Milestone.Number
	}

	return computeRecordChecksum(map[string]any{
		"title":        strings.TrimSpace(issue.Title),
		"body":         strings.TrimSpace(issue.Body),
		"state":        strings.ToLower(strings.TrimSpace(issue.State)),
		"state_reason": strings.ToLower(strings.TrimSpace(issue.StateReason)),
		"labels":       labels,
		"assignees":    assignees,
		"milestone":    milestoneNum,
	})
}

func computeGitHubCommentLoopHash(body string) string {
	return computeRecordChecksum(map[string]any{
		"body": strings.TrimSpace(body),
	})
}
