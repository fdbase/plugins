package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

const (
	feishuProjectSourceSystem       = "feishu_project"
	defaultFeishuProjectSourceTable = "feishu_project.work_items"
)

var (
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

	standardFieldKeys = map[string]bool{
		"priority":    true,
		"description": true,
		"owner":       true,
		"assignee":    true,
		"current_status_operator": true,
		"due_date":    true,
		"schedule":    true,
		"tags":        true,
		"labels":      true,
	}
)

type feishuWorkItem struct {
	ID              int64                   `json:"id"`
	Name            string                  `json:"name"`
	WorkItemTypeKey string                  `json:"work_item_type_key"`
	ProjectKey      string                  `json:"project_key"`
	SimpleName      string                  `json:"simple_name,omitempty"`
	Pattern         string                  `json:"pattern,omitempty"`
	SubStage        string                  `json:"sub_stage,omitempty"`
	WorkItemStatus  *feishuWorkItemStatus   `json:"work_item_status,omitempty"`
	CurrentNodes    []feishuWorkflowNodeRef `json:"current_nodes,omitempty"`
	Fields          []feishuFieldValuePair  `json:"fields,omitempty"`
	CreatedBy       string                  `json:"created_by,omitempty"`
	UpdatedBy       string                  `json:"updated_by,omitempty"`
	CreatedAt       int64                   `json:"created_at,omitempty"` // unix ms
	UpdatedAt       int64                   `json:"updated_at,omitempty"` // unix ms
	Deleted         bool                    `json:"deleted,omitempty"`
	DeletedBy       string                  `json:"deleted_by,omitempty"`
}

type feishuWorkItemStatus struct {
	StateKey  string `json:"state_key"`
	StateName string `json:"state_name,omitempty"`
	IsArchived bool  `json:"is_archived,omitempty"`
}

type feishuWorkflowNodeRef struct {
	ID       string   `json:"id"`
	StateKey string   `json:"state_key,omitempty"`
	Name     string   `json:"name"`
	Owners   []string `json:"owners,omitempty"`
}

type feishuFieldValuePair struct {
	FieldKey     string `json:"field_key"`
	FieldAlias   string `json:"field_alias,omitempty"`
	FieldTypeKey string `json:"field_type_key,omitempty"`
	FieldValue   any    `json:"field_value"`
}

type feishuFilterResponse struct {
	ErrCode    int              `json:"err_code"`
	ErrMsg     string           `json:"err_msg"`
	Data       []feishuWorkItem `json:"data"`
	Pagination struct {
		PageNum  int `json:"page_num"`
		PageSize int `json:"page_size"`
		Total    int `json:"total"`
	} `json:"pagination"`
}

type feishuWorkflowResponse struct {
	ErrCode int                `json:"err_code"`
	ErrMsg  string             `json:"err_msg"`
	Data    feishuWorkflowData `json:"data"`
}

type feishuWorkflowData struct {
	WorkflowNodes  []feishuWorkflowNode       `json:"workflow_nodes,omitempty"`
	StateFlowNodes []feishuWorkflowNode       `json:"state_flow_nodes,omitempty"`
	Connections    []feishuWorkflowConnection `json:"connections,omitempty"`
}

type feishuWorkflowNode struct {
	ID           string   `json:"id"`
	StateKey     string   `json:"state_key"`
	Name         string   `json:"name"`
	Status       int      `json:"status"` // 1=not_started, 2=in_progress, 3=finished
	Owners       []string `json:"owners,omitempty"`
	NextStateKey []string `json:"next_state_keys,omitempty"`
}

type feishuWorkflowConnection struct {
	SourceStateKey string `json:"source_state_key"`
	TargetStateKey string `json:"target_state_key"`
	TransitionID   int64  `json:"transition_id,omitempty"`
}

type feishuTransitionTarget struct {
	NodeID       string
	StateKey     string
	NodeName     string
	TransitionID int64
}

type feishuWebhookEnvelope struct {
	Schema            string                 `json:"schema,omitempty"`
	Token             string                 `json:"token,omitempty"`
	OriginTag         string                 `json:"origin_tag,omitempty"`
	InternalOriginTag string                 `json:"_origin_tag,omitempty"`
	Header            *feishuWebhookHeader   `json:"header,omitempty"`
	Event             *feishuWebhookEvent    `json:"event,omitempty"`
	EventType         string                 `json:"event_type,omitempty"`
	Payload           map[string]any         `json:"payload,omitempty"`
}

type feishuWebhookHeader struct {
	EventID    string `json:"event_id,omitempty"`
	EventType  string `json:"event_type,omitempty"`
	Token      string `json:"token,omitempty"`
	CreateTime string `json:"create_time,omitempty"`
}

type feishuWebhookEvent struct {
	ProjectKey      string          `json:"project_key,omitempty"`
	WorkItemTypeKey string          `json:"work_item_type_key,omitempty"`
	WorkItemID      int64           `json:"work_item_id,omitempty"`
	Operator        string          `json:"operator,omitempty"`
	OriginTag       string          `json:"origin_tag,omitempty"`
	InternalOrigin  string          `json:"_origin_tag,omitempty"`
	WorkItem        *feishuWorkItem `json:"work_item,omitempty"`
	Node            *feishuWorkflowNodeRef `json:"node,omitempty"`
	Comment         *feishuComment  `json:"comment,omitempty"`
}

type feishuComment struct {
	ID        string `json:"id,omitempty"`
	Content   string `json:"content,omitempty"`
	CreatedBy string `json:"created_by,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
}

func isValidCanonicalStatus(s string) bool {
	return canonicalStatuses[strings.ToLower(strings.TrimSpace(s))]
}

// mapFeishuStatusToCanonical maps Feishu Project workflow node/state to FDBase's 7 canonical statuses.
func mapFeishuStatusToCanonical(stateKey, stateName string, nodes []feishuWorkflowNodeRef, custom map[string]string) string {
	candidates := make([]string, 0, 2+len(nodes))
	if strings.TrimSpace(stateName) != "" {
		candidates = append(candidates, strings.TrimSpace(stateName))
	}
	if strings.TrimSpace(stateKey) != "" {
		candidates = append(candidates, strings.TrimSpace(stateKey))
	}
	for _, n := range nodes {
		if strings.TrimSpace(n.Name) != "" {
			candidates = append(candidates, strings.TrimSpace(n.Name))
		}
		if strings.TrimSpace(n.StateKey) != "" {
			candidates = append(candidates, strings.TrimSpace(n.StateKey))
		}
	}

	// 1. Honor explicit custom mappings first.
	for _, cand := range candidates {
		for k, v := range custom {
			if strings.EqualFold(strings.TrimSpace(k), cand) {
				nv := strings.ToLower(strings.TrimSpace(v))
				if isValidCanonicalStatus(nv) {
					return nv
				}
			}
		}
	}

	// 2. Semantic match across Chinese & English Feishu Project workflow states/nodes.
	for _, cand := range candidates {
		lower := strings.ToLower(cand)
		switch {
		case strings.Contains(lower, "cancel") ||
			strings.Contains(lower, "terminat") ||
			strings.Contains(lower, "reject") ||
			strings.Contains(lower, "abort") ||
			strings.Contains(lower, "已取消") ||
			strings.Contains(lower, "已终止") ||
			strings.Contains(lower, "已拒绝") ||
			strings.Contains(lower, "作废"):
			return "cancelled"
		case strings.Contains(lower, "block") ||
			strings.Contains(lower, "hold") ||
			strings.Contains(lower, "pause") ||
			strings.Contains(lower, "阻塞") ||
			strings.Contains(lower, "挂起"):
			return "blocked"
		case strings.Contains(lower, "review") ||
			strings.Contains(lower, "test") ||
			strings.Contains(lower, "qa") ||
			strings.Contains(lower, "verify") ||
			strings.Contains(lower, "uat") ||
			strings.Contains(lower, "测试") ||
			strings.Contains(lower, "验收") ||
			strings.Contains(lower, "评审"):
			return "in_review"
		case strings.Contains(lower, "backlog") ||
			strings.Contains(lower, "triage") ||
			strings.Contains(lower, "需求池") ||
			strings.Contains(lower, "待排期") ||
			strings.Contains(lower, "池"):
			return "backlog"
		case strings.Contains(lower, "done") ||
			strings.Contains(lower, "end") ||
			strings.Contains(lower, "finish") ||
			strings.Contains(lower, "close") ||
			strings.Contains(lower, "resolv") ||
			strings.Contains(lower, "released") ||
			strings.Contains(lower, "已完成") ||
			strings.Contains(lower, "已上线") ||
			strings.Contains(lower, "已关闭") ||
			strings.Contains(lower, "已解决") ||
			strings.Contains(lower, "已发布"):
			return "done"
		case strings.Contains(lower, "progress") ||
			strings.Contains(lower, "doing") ||
			strings.Contains(lower, "develop") ||
			strings.Contains(lower, "design") ||
			strings.Contains(lower, "implement") ||
			strings.Contains(lower, "进行中") ||
			strings.Contains(lower, "开发中") ||
			strings.Contains(lower, "设计中") ||
			strings.Contains(lower, "研发中"):
			return "in_progress"
		case strings.Contains(lower, "todo") ||
			strings.Contains(lower, "to do") ||
			strings.Contains(lower, "open") ||
			strings.Contains(lower, "start") ||
			strings.Contains(lower, "pending") ||
			strings.Contains(lower, "待开始") ||
			strings.Contains(lower, "待处理") ||
			strings.Contains(lower, "新建"):
			return "todo"
		}
	}
	return "todo"
}

func mapFeishuPriorityToCanonical(raw any) string {
	val := extractFeishuScalar(raw)
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "p0", "0", "urgent", "highest", "blocker", "critical", "紧急", "最高":
		return "P0"
	case "p1", "1", "high", "major", "高":
		return "P1"
	case "p2", "2", "medium", "normal", "中", "普通":
		return "P2"
	case "p3", "3", "low", "lowest", "minor", "低", "最低":
		return "P3"
	default:
		return "P2"
	}
}

func mapCanonicalPriorityToFeishu(priority string) string {
	switch strings.ToUpper(strings.TrimSpace(priority)) {
	case "P0", "URGENT", "HIGHEST":
		return "P0"
	case "P1", "HIGH":
		return "P1"
	case "P2", "MEDIUM":
		return "P2"
	case "P3", "LOW":
		return "P3"
	default:
		return strings.TrimSpace(priority)
	}
}

func mapFeishuWorkItemTypeToKind(typeKey string) string {
	switch strings.ToLower(strings.TrimSpace(typeKey)) {
	case "epic", "milestone_epic":
		return "epic"
	case "story", "requirement", "req":
		return "story"
	case "issue", "bug", "defect":
		return "bug"
	case "subtask", "sub_task":
		return "subtask"
	case "risk":
		return "risk"
	default:
		return "task"
	}
}

// mapFeishuUserIdentity maps user_key / open_id / verified email strictly via exact keys (no fuzzy name match).
func mapFeishuUserIdentity(rawID string, identityMap map[string]string) string {
	id := strings.TrimSpace(rawID)
	if id == "" {
		return ""
	}
	if len(identityMap) > 0 {
		if mapped := strings.TrimSpace(identityMap[id]); mapped != "" {
			return mapped
		}
		lower := strings.ToLower(id)
		if mapped := strings.TrimSpace(identityMap[lower]); mapped != "" {
			return mapped
		}
		for k, v := range identityMap {
			if strings.EqualFold(strings.TrimSpace(k), id) && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return "ext:feishu_project:" + id
}

func extractFeishuScalar(raw any) string {
	if raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case int64:
		return strconv.FormatInt(v, 10)
	case int:
		return strconv.Itoa(v)
	case map[string]any:
		for _, k := range []string{"label", "value", "name", "user_key", "open_id", "email"} {
			if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	case []any:
		if len(v) > 0 {
			return extractFeishuScalar(v[0])
		}
		return ""
	default:
		return ""
	}
}

func extractFeishuStringSlice(raw any) []string {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := extractFeishuScalar(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		if strings.TrimSpace(v) != "" {
			return []string{strings.TrimSpace(v)}
		}
		return nil
	default:
		return nil
	}
}

func computeFeishuWorkItemLoopHash(item feishuWorkItem) string {
	stateKey := ""
	stateName := ""
	if item.WorkItemStatus != nil {
		stateKey = strings.TrimSpace(item.WorkItemStatus.StateKey)
		stateName = strings.TrimSpace(item.WorkItemStatus.StateName)
	}
	nodeKeys := make([]string, 0, len(item.CurrentNodes))
	for _, n := range item.CurrentNodes {
		if k := firstNonEmpty(n.StateKey, n.ID, n.Name); k != "" {
			nodeKeys = append(nodeKeys, k)
		}
	}
	sort.Strings(nodeKeys)

	priority := "P2"
	description := ""
	assigneeRaw := ""
	dueDate := ""
	labels := make([]string, 0)

	for _, f := range item.Fields {
		fk := strings.ToLower(strings.TrimSpace(f.FieldKey))
		switch fk {
		case "priority":
			priority = mapFeishuPriorityToCanonical(f.FieldValue)
		case "description":
			description = extractFeishuScalar(f.FieldValue)
		case "owner", "assignee", "current_status_operator":
			if assigneeRaw == "" {
				assigneeRaw = extractFeishuScalar(f.FieldValue)
			}
		case "due_date", "schedule":
			if dueDate == "" {
				if m, ok := f.FieldValue.(map[string]any); ok {
					if endMS, ok := m["estimate_end_date"].(float64); ok && endMS > 0 {
						dueDate = time.UnixMilli(int64(endMS)).UTC().Format("2006-01-02")
					}
				} else {
					dueDate = extractFeishuScalar(f.FieldValue)
				}
			}
		case "tags", "labels":
			for _, lb := range extractFeishuStringSlice(f.FieldValue) {
				if t := strings.TrimSpace(lb); t != "" {
					labels = append(labels, t)
				}
			}
		}
	}
	if assigneeRaw == "" {
		for _, n := range item.CurrentNodes {
			if len(n.Owners) > 0 {
				assigneeRaw = strings.TrimSpace(n.Owners[0])
				break
			}
		}
	}
	sort.Strings(labels)

	return computeRecordChecksum(map[string]any{
		"name":          strings.TrimSpace(item.Name),
		"state_key":     stateKey,
		"state_name":    stateName,
		"current_nodes": nodeKeys,
		"priority":      priority,
		"description":   strings.TrimSpace(description),
		"owner":         strings.TrimSpace(assigneeRaw),
		"due_date":      strings.TrimSpace(dueDate),
		"labels":        labels,
	}, false)
}

func computeFeishuCommentLoopHash(content string) string {
	return computeRecordChecksum(map[string]any{
		"content": strings.TrimSpace(content),
	}, false)
}

func computeFeishuETag(item feishuWorkItem) string {
	stateKey := ""
	if item.WorkItemStatus != nil {
		stateKey = item.WorkItemStatus.StateKey
	}
	nodeIDs := make([]string, 0, len(item.CurrentNodes))
	for _, n := range item.CurrentNodes {
		nodeIDs = append(nodeIDs, firstNonEmpty(n.StateKey, n.ID, n.Name))
	}
	sort.Strings(nodeIDs)
	raw := fmt.Sprintf("feishu_project|%s|%d|%d|%s|%s|%s",
		strings.TrimSpace(item.ProjectKey),
		item.ID,
		item.UpdatedAt,
		strings.TrimSpace(item.Name),
		strings.TrimSpace(stateKey),
		strings.Join(nodeIDs, ","),
	)
	sum := sha256.Sum256([]byte(raw))
	return "fp-" + hex.EncodeToString(sum[:12])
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

func formatMillisISO(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func mapFeishuWorkItemToProjectedRecord(
	item feishuWorkItem,
	baseURL string,
	sourceTable string,
	now time.Time,
	cfg map[string]any,
	deleted bool,
) extsdk.ProjectedRecord {
	if strings.TrimSpace(sourceTable) == "" {
		sourceTable = defaultFeishuProjectSourceTable
	}
	sourcePK := strconv.FormatInt(item.ID, 10)
	projectKey := firstNonEmpty(item.ProjectKey, stringFromConfig(cfg, "project_key"))
	externalKey := sourcePK
	if projectKey != "" {
		externalKey = projectKey + "-" + sourcePK
	}

	customStatusMap := stringMapFromConfig(cfg, "status_mappings")
	identityMap := stringMapFromConfig(cfg, "identity_map")

	stateKey := ""
	stateName := ""
	if item.WorkItemStatus != nil {
		stateKey = strings.TrimSpace(item.WorkItemStatus.StateKey)
		stateName = strings.TrimSpace(item.WorkItemStatus.StateName)
	}
	statusRaw := firstNonEmpty(stateName, stateKey)
	if statusRaw == "" && len(item.CurrentNodes) > 0 {
		statusRaw = firstNonEmpty(item.CurrentNodes[0].Name, item.CurrentNodes[0].StateKey)
	}
	canonicalStatus := mapFeishuStatusToCanonical(stateKey, stateName, item.CurrentNodes, customStatusMap)

	priority := "P2"
	description := ""
	assigneeRaw := ""
	dueDate := ""
	var labels []string
	customFields := make(map[string]any)

	for _, f := range item.Fields {
		fk := strings.ToLower(strings.TrimSpace(f.FieldKey))
		if fk == "" {
			continue
		}
		switch fk {
		case "priority":
			priority = mapFeishuPriorityToCanonical(f.FieldValue)
		case "description":
			description = extractFeishuScalar(f.FieldValue)
		case "owner", "assignee", "current_status_operator":
			if assigneeRaw == "" {
				assigneeRaw = extractFeishuScalar(f.FieldValue)
			}
		case "due_date", "schedule":
			if dueDate == "" {
				if m, ok := f.FieldValue.(map[string]any); ok {
					if endMS, ok := m["estimate_end_date"].(float64); ok && endMS > 0 {
						dueDate = time.UnixMilli(int64(endMS)).UTC().Format("2006-01-02")
					}
				} else {
					dueDate = extractFeishuScalar(f.FieldValue)
				}
			}
		case "tags", "labels":
			labels = extractFeishuStringSlice(f.FieldValue)
		default:
			if !standardFieldKeys[fk] && f.FieldValue != nil {
				customFields[f.FieldKey] = f.FieldValue
			}
		}
	}

	if assigneeRaw == "" {
		for _, n := range item.CurrentNodes {
			if len(n.Owners) > 0 {
				assigneeRaw = n.Owners[0]
				break
			}
		}
	}
	assigneeID := mapFeishuUserIdentity(assigneeRaw, identityMap)
	reporterID := mapFeishuUserIdentity(item.CreatedBy, identityMap)

	externalURL := ""
	if baseURL != "" && projectKey != "" && item.WorkItemTypeKey != "" && item.ID > 0 {
		externalURL = fmt.Sprintf("%s/%s/%s/detail/%d", strings.TrimRight(baseURL, "/"), projectKey, item.WorkItemTypeKey, item.ID)
	}

	currentNodeNames := make([]string, 0, len(item.CurrentNodes))
	currentNodeKeys := make([]string, 0, len(item.CurrentNodes))
	for _, n := range item.CurrentNodes {
		if n.Name != "" {
			currentNodeNames = append(currentNodeNames, n.Name)
		}
		if k := firstNonEmpty(n.StateKey, n.ID); k != "" {
			currentNodeKeys = append(currentNodeKeys, k)
		}
	}

	etag := computeFeishuETag(item)
	data := map[string]any{
		"source_pk":          sourcePK,
		"external_key":       externalKey,
		"item_key":           externalKey,
		"title":              strings.TrimSpace(item.Name),
		"description_md":     description,
		"kind":               mapFeishuWorkItemTypeToKind(item.WorkItemTypeKey),
		"work_item_type_key": strings.TrimSpace(item.WorkItemTypeKey),
		"status_category":    canonicalStatus,
		"status_raw":         statusRaw,
		"state_key":          stateKey,
		"current_nodes":      currentNodeNames,
		"current_node_keys":  currentNodeKeys,
		"priority":           priority,
		"assignee_id":        assigneeID,
		"reporter_id":        reporterID,
		"due_date":           dueDate,
		"board_ref":          projectKey,
		"project_key":        projectKey,
		"labels":             labels,
		"external_url":       externalURL,
		"source_system":      feishuProjectSourceSystem,
		"source_etag":        etag,
		"created_at":         formatMillisISO(item.CreatedAt),
		"updated_at":         formatMillisISO(item.UpdatedAt),
	}
	if len(customFields) > 0 {
		data["custom_fields"] = customFields
	}

	isDeleted := deleted || item.Deleted
	checksum := computeRecordChecksum(data, isDeleted)
	return extsdk.ProjectedRecord{
		SourcePK: sourcePK,
		Data:     data,
		Deleted:  isDeleted,
		Lineage: extsdk.RecordLineage{
			SourceSystem:   feishuProjectSourceSystem,
			SourceTable:    sourceTable,
			SourcePK:       sourcePK,
			SyncedAt:       now.UTC(),
			SourceChecksum: checksum,
			SourceETag:     etag,
		},
	}
}

// selectFeishuNodeTransition verifies directed workflow graph reachability from active nodes
// before executing any node transition writeback. Illegal jumps are strictly rejected.
func selectFeishuNodeTransition(
	wf *feishuWorkflowData,
	currentStateKey string,
	targetNodeID string,
	targetStateKey string,
	targetStatusCategory string,
	customStatusMap map[string]string,
) (*feishuTransitionTarget, []string) {
	if wf == nil {
		return nil, nil
	}
	allNodes := make([]feishuWorkflowNode, 0, len(wf.WorkflowNodes)+len(wf.StateFlowNodes))
	allNodes = append(allNodes, wf.WorkflowNodes...)
	allNodes = append(allNodes, wf.StateFlowNodes...)

	nodeByKey := make(map[string]feishuWorkflowNode, len(allNodes))
	activeKeys := make(map[string]bool)
	for _, n := range allNodes {
		key := firstNonEmpty(n.StateKey, n.ID)
		if key != "" {
			nodeByKey[key] = n
		}
		if n.Status == 2 { // in-progress active workflow node
			if key != "" {
				activeKeys[key] = true
			}
		}
	}
	if cur := strings.TrimSpace(currentStateKey); cur != "" {
		activeKeys[cur] = true
	}

	// Build reachable next targets strictly from directed edges (connections + node.NextStateKey).
	type candidate struct {
		target feishuTransitionTarget
		label  string
	}
	reachable := make([]candidate, 0)
	seen := make(map[string]bool)

	addCandidate := func(targetKey string, transitionID int64) {
		k := strings.TrimSpace(targetKey)
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		n := nodeByKey[k]
		t := feishuTransitionTarget{
			NodeID:       firstNonEmpty(n.ID, k),
			StateKey:     firstNonEmpty(n.StateKey, k),
			NodeName:     firstNonEmpty(n.Name, k),
			TransitionID: transitionID,
		}
		reachable = append(reachable, candidate{
			target: t,
			label:  fmt.Sprintf("%s(%s)", t.StateKey, t.NodeName),
		})
	}

	for _, conn := range wf.Connections {
		src := strings.TrimSpace(conn.SourceStateKey)
		if len(activeKeys) == 0 || activeKeys[src] {
			addCandidate(conn.TargetStateKey, conn.TransitionID)
		}
	}
	for _, n := range allNodes {
		key := firstNonEmpty(n.StateKey, n.ID)
		if activeKeys[key] {
			for _, nextKey := range n.NextStateKey {
				addCandidate(nextKey, 0)
			}
		}
	}

	allowed := make([]string, 0, len(reachable))
	for _, c := range reachable {
		allowed = append(allowed, c.label)
	}
	sort.Strings(allowed)

	wantNodeID := strings.TrimSpace(targetNodeID)
	wantStateKey := strings.TrimSpace(targetStateKey)
	wantCat := strings.ToLower(strings.TrimSpace(targetStatusCategory))

	for _, c := range reachable {
		if wantNodeID != "" && (strings.EqualFold(c.target.NodeID, wantNodeID) || strings.EqualFold(c.target.StateKey, wantNodeID)) {
			t := c.target
			return &t, allowed
		}
	}
	for _, c := range reachable {
		if wantStateKey != "" && (strings.EqualFold(c.target.StateKey, wantStateKey) || strings.EqualFold(c.target.NodeName, wantStateKey)) {
			t := c.target
			return &t, allowed
		}
	}
	if wantNodeID == "" && wantStateKey == "" && wantCat != "" && isValidCanonicalStatus(wantCat) {
		for _, c := range reachable {
			if mapFeishuStatusToCanonical(c.target.StateKey, c.target.NodeName, nil, customStatusMap) == wantCat {
				t := c.target
				return &t, allowed
			}
		}
	}

	return nil, allowed
}

func stringFromConfig(cfg map[string]any, key string) string {
	if cfg == nil {
		return ""
	}
	if v, ok := cfg[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
