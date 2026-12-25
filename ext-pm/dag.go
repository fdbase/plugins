package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// WouldCreateDependencyCycle checks whether adding edge (fromID -> toID) in a `blocks` DAG
// creates a self-loop or any transitive cycle.
func WouldCreateDependencyCycle(existing []Dependency, fromID, toID string) bool {
	fromID = strings.TrimSpace(fromID)
	toID = strings.TrimSpace(toID)
	if fromID == "" || toID == "" || fromID == toID {
		return true
	}
	adj := make(map[string][]string)
	for _, d := range existing {
		if d.Relation != RelationBlocks {
			continue
		}
		adj[d.FromItemID] = append(adj[d.FromItemID], d.ToItemID)
	}
	// If fromID is already reachable from toID, adding fromID -> toID closes a cycle.
	visited := map[string]bool{toID: true}
	queue := []string{toID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range adj[cur] {
			if nxt == fromID {
				return true
			}
			if !visited[nxt] {
				visited[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	return false
}

// ComputeCriticalPath returns the ordered item IDs on the longest weighted dependency path
// across open/active `blocks` edges in a board using Kahn topological sort + longest-path DP.
func ComputeCriticalPath(items []WorkItem, deps []Dependency) []string {
	itemByID := make(map[string]WorkItem, len(items))
	for _, it := range items {
		if it.DeletedAt == nil && it.StatusCategory != StatusCancelled {
			itemByID[it.ID] = it
		}
	}
	if len(itemByID) == 0 {
		return nil
	}

	adj := make(map[string][]Dependency)
	inDeg := make(map[string]int, len(itemByID))
	for id := range itemByID {
		inDeg[id] = 0
	}
	for _, d := range deps {
		if d.Relation != RelationBlocks {
			continue
		}
		if _, okFrom := itemByID[d.FromItemID]; !okFrom {
			continue
		}
		if _, okTo := itemByID[d.ToItemID]; !okTo {
			continue
		}
		adj[d.FromItemID] = append(adj[d.FromItemID], d)
		inDeg[d.ToItemID]++
	}

	queue := make([]string, 0)
	for id, deg := range inDeg {
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	sort.Strings(queue)

	topo := make([]string, 0, len(itemByID))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		topo = append(topo, cur)
		edges := adj[cur]
		sort.Slice(edges, func(i, j int) bool { return edges[i].ToItemID < edges[j].ToItemID })
		for _, e := range edges {
			inDeg[e.ToItemID]--
			if inDeg[e.ToItemID] == 0 {
				queue = append(queue, e.ToItemID)
			}
		}
	}
	if len(topo) == 0 {
		return nil
	}

	weightOf := func(it WorkItem) int {
		if d := estimateItemDurationDays(it); d > 0 {
			return d
		}
		if it.StoryPoints > 0 {
			return int(it.StoryPoints)
		}
		return 1
	}

	dist := make(map[string]int, len(topo))
	prev := make(map[string]string, len(topo))
	for _, id := range topo {
		dist[id] = weightOf(itemByID[id])
	}
	for _, u := range topo {
		for _, e := range adj[u] {
			lag := e.LagDays
			if lag < 0 {
				lag = 0
			}
			cand := dist[u] + lag + weightOf(itemByID[e.ToItemID])
			if cand > dist[e.ToItemID] {
				dist[e.ToItemID] = cand
				prev[e.ToItemID] = u
			}
		}
	}

	bestEnd := ""
	bestDist := -1
	for _, id := range topo {
		if dist[id] > bestDist {
			bestDist = dist[id]
			bestEnd = id
		}
	}
	if bestEnd == "" {
		return nil
	}

	// Only report a multi-node critical path if dependency edges exist; otherwise pick highest-weight open item.
	path := make([]string, 0)
	for cur := bestEnd; cur != ""; cur = prev[cur] {
		path = append(path, cur)
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	return path
}

func estimateItemDurationDays(it WorkItem) int {
	if it.StartDate == "" || it.DueDate == "" {
		return 0
	}
	s, err1 := time.Parse("2006-01-02", it.StartDate)
	e, err2 := time.Parse("2006-01-02", it.DueDate)
	if err1 != nil || err2 != nil || e.Before(s) {
		return 0
	}
	days := int(e.Sub(s).Hours()/24) + 1
	if days < 1 {
		return 1
	}
	return days
}

// BuildBoardRiskSnapshot evaluates blocked work items, overdue items, at-risk milestones,
// critical path, and generates structured AI reschedule proposals.
func BuildBoardRiskSnapshot(board *Board, items []WorkItem, milestones []Milestone, deps []Dependency, now time.Time, riskWindowDays int) RiskSnapshot {
	if riskWindowDays <= 0 {
		riskWindowDays = 3
	}
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)

	blockedByItem := make(map[string][]string)
	itemMap := make(map[string]WorkItem, len(items))
	for _, it := range items {
		itemMap[it.ID] = it
	}
	for _, d := range deps {
		if d.Relation == RelationBlocks {
			if from, ok := itemMap[d.FromItemID]; ok && from.StatusCategory != StatusDone && from.StatusCategory != StatusCancelled {
				blockedByItem[d.ToItemID] = append(blockedByItem[d.ToItemID], from.ItemKey)
			}
		}
	}

	blocked := make([]RiskItemAlert, 0)
	overdue := make([]RiskItemAlert, 0)
	proposals := make([]RescheduleProposal, 0)

	for _, it := range items {
		if it.DeletedAt != nil || it.StatusCategory == StatusDone || it.StatusCategory == StatusCancelled {
			continue
		}
		if it.StatusCategory == StatusBlocked || len(blockedByItem[it.ID]) > 0 {
			reason := "任务当前处于阻塞状态"
			if blockers := blockedByItem[it.ID]; len(blockers) > 0 {
				sort.Strings(blockers)
				reason = fmt.Sprintf("受前置任务 %s 阻塞", strings.Join(blockers, ", "))
			}
			blocked = append(blocked, RiskItemAlert{
				ItemID:   it.ID,
				ItemKey:  it.ItemKey,
				Title:    it.Title,
				Priority: it.Priority,
				DueDate:  it.DueDate,
				Status:   it.StatusCategory,
				Reason:   reason,
			})
		}
		if it.DueDate != "" {
			if due, err := time.Parse("2006-01-02", it.DueDate); err == nil && due.Before(today) {
				daysLate := int(today.Sub(due).Hours() / 24)
				if daysLate < 1 {
					daysLate = 1
				}
				overdue = append(overdue, RiskItemAlert{
					ItemID:      it.ID,
					ItemKey:     it.ItemKey,
					Title:       it.Title,
					Priority:    it.Priority,
					DueDate:     it.DueDate,
					Status:      it.StatusCategory,
					DaysOverdue: daysLate,
					Reason:      fmt.Sprintf("已逾期 %d 天", daysLate),
				})
				suggested := today.AddDate(0, 0, maxInt(3, daysLate)).Format("2006-01-02")
				proposals = append(proposals, RescheduleProposal{
					TargetType:      "work_item",
					TargetID:        it.ID,
					TargetKey:       it.ItemKey,
					TargetTitle:     it.Title,
					CurrentDueDate:  it.DueDate,
					ProposedDueDate: suggested,
					TargetCycleID:   it.CycleID,
					DelayDays:       maxInt(3, daysLate),
					Reason:          fmt.Sprintf("任务已逾期 %d 天，建议顺延截止日至 %s", daysLate, suggested),
					ExpectedVersion: it.Version,
				})
			}
		}
	}

	atRiskMS := make([]RiskMilestoneAlert, 0)
	for _, ms := range milestones {
		if ms.DeletedAt != nil || ms.Status == "achieved" || ms.Status == "cancelled" {
			continue
		}
		openCount := 0
		blockedCount := 0
		for _, it := range items {
			if it.DeletedAt != nil || it.MilestoneID != ms.ID {
				continue
			}
			if it.StatusCategory != StatusDone && it.StatusCategory != StatusCancelled {
				openCount++
				if it.StatusCategory == StatusBlocked || len(blockedByItem[it.ID]) > 0 {
					blockedCount++
				}
			}
		}
		if ms.TargetDate == "" {
			continue
		}
		target, err := time.Parse("2006-01-02", ms.TargetDate)
		if err != nil {
			continue
		}
		daysLeft := int(target.Sub(today).Hours() / 24)
		if openCount > 0 && (daysLeft <= riskWindowDays || blockedCount > 0 || ms.Status == "at_risk" || ms.Status == "delayed") {
			reason := fmt.Sprintf("距目标日 %d 天，仍有 %d 项未完成", daysLeft, openCount)
			if daysLeft < 0 {
				reason = fmt.Sprintf("已超目标日 %d 天，仍有 %d 项未完成", -daysLeft, openCount)
			} else if blockedCount > 0 {
				reason = fmt.Sprintf("存在 %d 项阻塞任务，共 %d 项未完成", blockedCount, openCount)
			}
			atRiskMS = append(atRiskMS, RiskMilestoneAlert{
				MilestoneID: ms.ID,
				Title:       ms.Title,
				TargetDate:  ms.TargetDate,
				OpenItems:   openCount,
				Reason:      reason,
			})
			delay := maxInt(5, -daysLeft+5)
			suggestedDate := target.AddDate(0, 0, delay).Format("2006-01-02")
			proposals = append(proposals, RescheduleProposal{
				TargetType:      "milestone",
				TargetID:        ms.ID,
				TargetTitle:     ms.Title,
				CurrentDueDate:  ms.TargetDate,
				ProposedDueDate: suggestedDate,
				DelayDays:       delay,
				Reason:          reason,
				ExpectedVersion: ms.Version,
			})
		}
	}

	cp := ComputeCriticalPath(items, deps)
	summary := fmt.Sprintf("扫描完成：%d 项阻塞、%d 项逾期、%d 个风险里程碑，关键路径含 %d 个节点。",
		len(blocked), len(overdue), len(atRiskMS), len(cp))

	return RiskSnapshot{
		ID:                  newID("risk"),
		OrgID:               board.OrgID,
		SpaceID:             board.SpaceID,
		BoardID:             board.ID,
		Summary:             summary,
		AtRiskMilestones:    atRiskMS,
		BlockedItems:        blocked,
		OverdueItems:        overdue,
		CriticalPathIDs:     cp,
		ProposedReschedules: proposals,
		CreatedAt:           now.UTC(),
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
