package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// ApprovalStorage defines the dual-mode, tenant-scoped persistence contract implemented by MemStore and PGStore.
type ApprovalStorage interface {
	StorageMode() string
	Close()
	ListTemplates(ctx context.Context, activeOnly bool) ([]Template, error)
	GetTemplate(ctx context.Context, idOrCode string) (*Template, error)
	UpsertTemplate(ctx context.Context, in UpsertTemplateInput, actor string) (*Template, error)
	Submit(ctx context.Context, in SubmitApprovalInput, actor string) (*ApprovalRequest, bool, error)
	Decide(ctx context.Context, in DecideApprovalInput, actor string) (*ApprovalRequest, *AuditEntry, error)
	GetDetail(ctx context.Context, requestID string) (*ApprovalDetail, error)
	ListInbox(ctx context.Context, filter ListInboxFilter) (*InboxResult, error)
	ListAuditEntries(ctx context.Context, requestID string) ([]AuditEntry, error)
	CheckSLAAndAudit(ctx context.Context, in CheckSLAAndAuditInput) (*SLAAndAuditReport, error)
	VerifyAuditChain(ctx context.Context) (*AuditVerification, error)
	SetL1ApprovalID(ctx context.Context, requestID, l1ApprovalID string) error
	GetRequestByL1ApprovalID(ctx context.Context, l1ApprovalID string) (*ApprovalRequest, error)
	PendingCount() int
}

// StoreConfig configures store time source and defaults.
type StoreConfig struct {
	DefaultCurrency string
	DefaultSLAHours int
	Now             func() time.Time
}

func formatRequestNo(ts time.Time, seq int64) string {
	return fmt.Sprintf("AP-%s-%04d", ts.UTC().Format("20060102"), seq)
}

func formatRequestID(seq int64) string {
	return fmt.Sprintf("apr_%06d", seq)
}

func formatAuditEntryID(seq int64) string {
	return fmt.Sprintf("aud_%06d", seq)
}

func matchesRequestFilter(req ApprovalRequest, filter ListInboxFilter) bool {
	scope := strings.ToLower(strings.TrimSpace(filter.Scope))
	actor := strings.TrimSpace(filter.Actor)
	switch scope {
	case "inbox":
		if req.Status != StatusPending || actor == "" || !containsFold(req.PendingApprovers, actor) {
			return false
		}
	case "submitted":
		if actor == "" || !strings.EqualFold(req.Applicant, actor) {
			return false
		}
	}

	if st := strings.ToLower(strings.TrimSpace(filter.Status)); st != "" && st != "all" {
		if strings.ToLower(req.Status) != st {
			return false
		}
	}
	if cat := strings.ToLower(strings.TrimSpace(filter.Category)); cat != "" && cat != "all" {
		if strings.ToLower(req.Category) != cat {
			return false
		}
	}
	if q := strings.ToLower(strings.TrimSpace(filter.Query)); q != "" {
		hay := strings.ToLower(strings.Join([]string{
			req.RequestID,
			req.RequestNo,
			req.Title,
			req.TemplateName,
			req.Applicant,
			req.Department,
			req.Summary,
		}, " "))
		if !strings.Contains(hay, q) {
			return false
		}
	}
	return true
}

func computeInboxSummary(all []ApprovalRequest, actor string, auditVerified bool) InboxSummary {
	var s InboxSummary
	s.AuditVerified = auditVerified
	for _, r := range all {
		switch r.Status {
		case StatusPending:
			s.TotalPending++
			if actor != "" && containsFold(r.PendingApprovers, actor) {
				s.PendingMyAction++
			}
			if r.SLAOverdue {
				s.OverdueCount++
			}
		case StatusApproved:
			s.TotalApproved++
		case StatusRejected:
			s.TotalRejected++
		case StatusReturned:
			s.TotalReturned++
		case StatusCancelled:
			s.TotalCancelled++
		}
		if actor != "" && strings.EqualFold(r.Applicant, actor) {
			s.SubmittedByMe++
		}
	}
	return s
}

func cloneTemplate(t Template) Template {
	cp := t
	cp.Fields = make([]FieldDef, len(t.Fields))
	for i, f := range t.Fields {
		cp.Fields[i] = f
		cp.Fields[i].Options = append([]string(nil), f.Options...)
	}
	cp.Stages = make([]StageDef, len(t.Stages))
	for i, st := range t.Stages {
		cp.Stages[i] = st
		cp.Stages[i].Approvers = append([]string(nil), st.Approvers...)
		cp.Stages[i].CC = append([]string(nil), st.CC...)
		cp.Stages[i].Conditions = make([]ConditionRule, len(st.Conditions))
		for j, c := range st.Conditions {
			nc := c
			if c.ValueInt != nil {
				v := *c.ValueInt
				nc.ValueInt = &v
			}
			nc.ValueList = append([]string(nil), c.ValueList...)
			cp.Stages[i].Conditions[j] = nc
		}
	}
	return cp
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func cloneRequest(r ApprovalRequest) ApprovalRequest {
	cp := r
	if r.MarginBps != nil {
		v := *r.MarginBps
		cp.MarginBps = &v
	}
	cp.FormData = cloneMap(r.FormData)
	cp.Attachments = append([]string(nil), r.Attachments...)
	cp.CCUsers = append([]string(nil), r.CCUsers...)
	cp.PendingApprovers = append([]string(nil), r.PendingApprovers...)
	cp.CurrentDueAt = cloneTimePtr(r.CurrentDueAt)
	cp.CompletedAt = cloneTimePtr(r.CompletedAt)
	cp.Stages = make([]StageInstance, len(r.Stages))
	for i, st := range r.Stages {
		nst := st
		nst.Approvers = append([]string(nil), st.Approvers...)
		nst.CC = append([]string(nil), st.CC...)
		nst.StartedAt = cloneTimePtr(st.StartedAt)
		nst.DueAt = cloneTimePtr(st.DueAt)
		nst.CompletedAt = cloneTimePtr(st.CompletedAt)
		nst.LastRemindedAt = cloneTimePtr(st.LastRemindedAt)
		nst.Votes = append([]StageVote(nil), st.Votes...)
		nst.Delegations = append([]DelegationRecord(nil), st.Delegations...)
		cp.Stages[i] = nst
	}
	return cp
}

func cloneAuditEntry(e AuditEntry) AuditEntry {
	cp := e
	cp.Details = cloneMap(e.Details)
	return cp
}
