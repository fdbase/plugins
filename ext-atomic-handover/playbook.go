package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/plugins/internal/appstorekit"
)

type customerAccumulator struct {
	brief            CustomerHandoverBrief
	sourceSet        map[string]struct{}
	negativeCount    int
	overdueOrderCnt  int
	activeOrderItems []AssetItem
}

// GeneratePlaybook compiles a prioritized 《客户交接手册》 Markdown document with
// inline source citations and the successor's top urgent next-week action list.
// When req.PlanID is set, it hydrates employee & asset context from the stored plan
// and appends a playbook.generated audit event to the plan's hash chain.
func (e *HandoverEngine) GeneratePlaybook(ctx context.Context, req PlaybookRequest) (*PlaybookResult, error) {
	scope, err := appstorekit.RequireTenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	cfg := e.snapshotConfig()
	now := cfg.Now().UTC()

	var linkedPlan *HandoverPlan
	planID := strings.TrimSpace(req.PlanID)
	if planID != "" {
		p, ok := e.store.GetPlan(ctx, scope, planID)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrPlanNotFound, planID)
		}
		linkedPlan = p
	}

	fromEmp := normalizeEmployee(req.FromEmployee)
	toEmp := normalizeEmployee(req.ToEmployee)
	if linkedPlan != nil {
		if fromEmp.ID == "" {
			fromEmp = linkedPlan.FromEmployee
		}
		if toEmp.ID == "" {
			toEmp = linkedPlan.ToEmployee
		}
	}

	refDateStr := strings.TrimSpace(req.ReferenceDate)
	var refDate time.Time
	if refDateStr != "" {
		parsed, err := time.Parse("2006-01-02", refDateStr)
		if err != nil {
			return nil, fmt.Errorf("%w: reference_date must be YYYY-MM-DD", ErrInvalidInput)
		}
		refDate = parsed.UTC()
	} else {
		refDate = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		refDateStr = refDate.Format("2006-01-02")
	}

	topLimit := req.TopTodoLimit
	if topLimit <= 0 {
		topLimit = cfg.MaxPlaybookTodos
	}
	if topLimit > 50 {
		topLimit = 50
	}

	byID := make(map[string]*customerAccumulator)
	nameToID := make(map[string]string)

	ensureCustomer := func(id, name string) *customerAccumulator {
		cid := strings.TrimSpace(id)
		cname := strings.TrimSpace(name)
		if cid == "" && cname != "" {
			if existing, ok := nameToID[strings.ToLower(cname)]; ok {
				cid = existing
			} else {
				cid = "cust_" + sha256Hex([]byte(strings.ToLower(cname)))[:8]
			}
		}
		if cid == "" {
			cid = "cust_general"
			if cname == "" {
				cname = "未归属特定客户事项"
			}
		}
		acc, ok := byID[cid]
		if !ok {
			if cname == "" {
				cname = cid
			}
			acc = &customerAccumulator{
				brief: CustomerHandoverBrief{
					CustomerID:   cid,
					CustomerName: cname,
					Tier:         "B",
					HealthStatus: "healthy",
					Currency:     "CNY",
				},
				sourceSet: make(map[string]struct{}),
			}
			byID[cid] = acc
		} else if cname != "" && (acc.brief.CustomerName == "" || acc.brief.CustomerName == cid) {
			acc.brief.CustomerName = cname
		}
		if acc.brief.CustomerName != "" {
			nameToID[strings.ToLower(acc.brief.CustomerName)] = cid
		}
		return acc
	}

	addSource := func(acc *customerAccumulator, ref string) string {
		r := strings.TrimSpace(ref)
		if r == "" {
			r = "内部交接盘点记录"
		}
		acc.sourceSet[r] = struct{}{}
		return r
	}

	// 1. Seed from explicit CustomerProfile entries.
	for _, cp := range req.Customers {
		acc := ensureCustomer(cp.CustomerID, cp.CustomerName)
		if t := strings.TrimSpace(cp.Tier); t != "" {
			acc.brief.Tier = strings.ToUpper(t)
		}
		if cp.AnnualValueCents > acc.brief.AnnualValueCents {
			acc.brief.AnnualValueCents = cp.AnnualValueCents
		}
		if cur := strings.TrimSpace(cp.Currency); cur != "" {
			acc.brief.Currency = normalizeCurrency(cur)
		}
		if hs := strings.ToLower(strings.TrimSpace(cp.HealthStatus)); hs != "" {
			acc.brief.HealthStatus = hs
		}
		if notes := strings.TrimSpace(cp.Notes); notes != "" {
			acc.brief.Notes = notes
		}
		acc.brief.ContactSummary = formatContactSummary(cp)
	}

	// 2. Hydrate linked plan assets (customers, orders, receivables, pending approvals).
	var pendingApprovals []AssetItem
	if linkedPlan != nil {
		for _, a := range linkedPlan.Assets {
			switch a.Type {
			case AssetCustomer:
				acc := ensureCustomer(a.ID, a.Title)
				if a.AmountCents > acc.brief.AnnualValueCents {
					acc.brief.AnnualValueCents = a.AmountCents
				}
				if a.Currency != "" {
					acc.brief.Currency = normalizeCurrency(a.Currency)
				}
				addSource(acc, fmt.Sprintf("客户档案 #%s", a.ID))
			case AssetOrder:
				cid := firstNonEmpty(a.CustomerID, a.ID)
				cname := firstNonEmpty(a.CustomerName, a.Title)
				acc := ensureCustomer(cid, cname)
				acc.brief.ActiveOrdersCount++
				acc.activeOrderItems = append(acc.activeOrderItems, a)
				if a.OverdueDays > 0 || strings.EqualFold(a.Status, "overdue") {
					acc.overdueOrderCnt++
				}
				src := addSource(acc, fmt.Sprintf("在途订单 #%s", a.ID))
				summary := fmt.Sprintf("订单「%s」（状态：%s，金额：%s", a.Title, a.Status, formatMoneyCents(a.AmountCents, a.Currency))
				if a.OverdueDays > 0 {
					summary += fmt.Sprintf("，已逾期 %d 天", a.OverdueDays)
				}
				if a.DueDate != "" {
					summary += fmt.Sprintf("，约定日期 %s", a.DueDate)
				}
				summary += "）"
				acc.brief.OrderNotes = append(acc.brief.OrderNotes, CitedSnippet{
					Date:      a.DueDate,
					Title:     a.Title,
					Summary:   summary,
					SourceRef: src,
				})
			case AssetReceivable:
				cid := firstNonEmpty(a.CustomerID, a.ID)
				cname := firstNonEmpty(a.CustomerName, a.Title)
				acc := ensureCustomer(cid, cname)
				src := addSource(acc, fmt.Sprintf("应收账款 #%s", a.ID))
				rec := ReceivableEntry{
					InvoiceID:    a.ID,
					CustomerID:   acc.brief.CustomerID,
					CustomerName: acc.brief.CustomerName,
					AmountCents:  a.AmountCents,
					Currency:     normalizeCurrency(a.Currency),
					DueDate:      a.DueDate,
					OverdueDays:  a.OverdueDays,
					Status:       a.Status,
					SourceRef:    src,
					Notes:        a.Title,
				}
				acc.brief.Receivables = append(acc.brief.Receivables, rec)
			case AssetApproval:
				if strings.EqualFold(a.Status, "pending") || a.Status == "" {
					pendingApprovals = append(pendingApprovals, a)
				}
			}
		}
	}

	// 3. Merge explicit receivables (deduplicating by InvoiceID if already hydrated from plan).
	seenInvoices := make(map[string]struct{})
	for _, acc := range byID {
		for _, r := range acc.brief.Receivables {
			if r.InvoiceID != "" {
				seenInvoices[acc.brief.CustomerID+"::"+r.InvoiceID] = struct{}{}
			}
		}
	}
	for i, r := range req.Receivables {
		acc := ensureCustomer(r.CustomerID, r.CustomerName)
		invID := strings.TrimSpace(r.InvoiceID)
		if invID == "" {
			invID = fmt.Sprintf("AR-%d", i+1)
		}
		key := acc.brief.CustomerID + "::" + invID
		if _, dup := seenInvoices[key]; dup {
			continue
		}
		seenInvoices[key] = struct{}{}

		src := strings.TrimSpace(r.SourceRef)
		if src == "" {
			src = fmt.Sprintf("应收单据 #%s", invID)
		}
		src = addSource(acc, src)
		entry := ReceivableEntry{
			InvoiceID:    invID,
			CustomerID:   acc.brief.CustomerID,
			CustomerName: acc.brief.CustomerName,
			AmountCents:  r.AmountCents,
			Currency:     normalizeCurrency(r.Currency),
			DueDate:      strings.TrimSpace(r.DueDate),
			OverdueDays:  r.OverdueDays,
			Status:       strings.ToLower(strings.TrimSpace(r.Status)),
			SourceRef:    src,
			Notes:        strings.TrimSpace(r.Notes),
		}
		if entry.Status == "" {
			if entry.OverdueDays > 0 {
				entry.Status = "overdue"
			} else {
				entry.Status = "open"
			}
		}
		acc.brief.Receivables = append(acc.brief.Receivables, entry)
	}

	// 4. Merge historical interactions (emails, meetings, order notes, etc.) with source citations.
	for i, inter := range req.Interactions {
		if strings.TrimSpace(inter.Summary) == "" && len(inter.KeyPoints) == 0 {
			continue
		}
		acc := ensureCustomer(inter.CustomerID, inter.CustomerName)
		srcType := strings.ToLower(strings.TrimSpace(inter.SourceType))
		srcRef := strings.TrimSpace(inter.SourceRef)
		if srcRef == "" {
			idPart := firstNonEmpty(inter.SourceID, fmt.Sprintf("%d", i+1))
			titlePart := strings.TrimSpace(inter.SourceTitle)
			if titlePart != "" {
				srcRef = fmt.Sprintf("%s %s（#%s）", sourceTypeLabel(srcType), titlePart, idPart)
			} else {
				srcRef = fmt.Sprintf("%s #%s", sourceTypeLabel(srcType), idPart)
			}
		}
		srcRef = addSource(acc, srcRef)

		snippet := CitedSnippet{
			Date:      strings.TrimSpace(inter.OccurredAt),
			Title:     strings.TrimSpace(inter.SourceTitle),
			Summary:   strings.TrimSpace(inter.Summary),
			KeyPoints: append([]string(nil), inter.KeyPoints...),
			Sentiment: strings.ToLower(strings.TrimSpace(inter.Sentiment)),
			SourceRef: srcRef,
		}
		if snippet.Sentiment == "negative" {
			acc.negativeCount++
		}
		switch srcType {
		case "email":
			acc.brief.EmailSummaries = append(acc.brief.EmailSummaries, snippet)
		case "meeting":
			acc.brief.MeetingNotes = append(acc.brief.MeetingNotes, snippet)
		case "order_note":
			acc.brief.OrderNotes = append(acc.brief.OrderNotes, snippet)
		default:
			acc.brief.OtherNotes = append(acc.brief.OtherNotes, snippet)
		}
	}

	// 5. Merge open promises.
	for i, pr := range req.Promises {
		if strings.TrimSpace(pr.Description) == "" {
			continue
		}
		acc := ensureCustomer(pr.CustomerID, pr.CustomerName)
		pid := firstNonEmpty(pr.PromiseID, fmt.Sprintf("PRM-%d", i+1))
		src := strings.TrimSpace(pr.SourceRef)
		if src == "" {
			src = fmt.Sprintf("客户承诺记录 #%s", pid)
		}
		src = addSource(acc, src)

		status := strings.ToLower(strings.TrimSpace(pr.Status))
		if status == "" {
			status = "open"
		}
		if status != "fulfilled" && pr.DueDate != "" {
			if d, err := time.Parse("2006-01-02", strings.TrimSpace(pr.DueDate)); err == nil && d.Before(refDate) {
				status = "overdue"
			}
		}
		sev := strings.ToLower(strings.TrimSpace(pr.Severity))
		if sev == "" {
			sev = "medium"
		}
		item := OpenPromise{
			PromiseID:    pid,
			CustomerID:   acc.brief.CustomerID,
			CustomerName: acc.brief.CustomerName,
			Description:  strings.TrimSpace(pr.Description),
			DueDate:      strings.TrimSpace(pr.DueDate),
			Severity:     sev,
			Status:       status,
			SourceRef:    src,
			OwnerNote:    strings.TrimSpace(pr.OwnerNote),
		}
		acc.brief.Promises = append(acc.brief.Promises, item)
		if status != "fulfilled" {
			acc.brief.OpenPromisesCount++
		}
	}

	if len(byID) == 0 && len(pendingApprovals) == 0 {
		return nil, fmt.Errorf("%w: at least one customer, interaction, promise, receivable, or valid plan_id is required", ErrInvalidInput)
	}

	// 6. Compute urgency scores, totals, citations, and extract next-week urgent todos.
	todos := make([]PlaybookTodo, 0)
	briefs := make([]CustomerHandoverBrief, 0, len(byID))
	globalSources := make(map[string]struct{})

	for _, acc := range byID {
		var openAR, overdueAR int64
		maxOverdueDays := 0
		for _, r := range acc.brief.Receivables {
			if r.AmountCents > 0 {
				openAR += r.AmountCents
			}
			isOverdue := r.OverdueDays > 0 || strings.EqualFold(r.Status, "overdue") || strings.EqualFold(r.Status, "disputed")
			if isOverdue && r.AmountCents > 0 {
				overdueAR += r.AmountCents
				if r.OverdueDays > maxOverdueDays {
					maxOverdueDays = r.OverdueDays
				}
			}
			// Generate next-week todo for overdue or due-within-7-days receivables.
			daysUntilDue, hasDue := daysUntil(refDate, r.DueDate)
			if isOverdue || (hasDue && daysUntilDue <= 7) {
				score := 70
				prio := "P1"
				action := fmt.Sprintf("联系 %s 核对账单 %s（金额 %s），确认本周回款排期。", acc.brief.CustomerName, r.InvoiceID, formatMoneyCents(r.AmountCents, r.Currency))
				if isOverdue {
					score += 20 + minInt(r.OverdueDays, 60)/2
					if r.AmountCents >= e.cfg.HighValueThresholdCents || r.OverdueDays >= 15 {
						prio = "P0"
						score += 15
					}
					action = fmt.Sprintf("紧急催收逾期 %d 天的账款 %s（%s），同步说明新对接人已接手跟进。", r.OverdueDays, r.InvoiceID, formatMoneyCents(r.AmountCents, r.Currency))
				}
				todos = append(todos, PlaybookTodo{
					UrgencyScore: score,
					Priority:     prio,
					Category:     "overdue_receivable",
					CustomerID:   acc.brief.CustomerID,
					CustomerName: acc.brief.CustomerName,
					Title:        fmt.Sprintf("应收催收与对账：%s（%s）", r.InvoiceID, formatMoneyCents(r.AmountCents, r.Currency)),
					Action:       action,
					DueDate:      r.DueDate,
					AmountCents:  r.AmountCents,
					Currency:     r.Currency,
					SourceRefs:   []string{r.SourceRef},
				})
			}
		}

		acc.brief.OpenReceivableCents = openAR
		acc.brief.OverdueReceivableCents = overdueAR

		// Generate next-week todos for open/overdue promises.
		overduePromiseCnt := 0
		criticalPromiseCnt := 0
		for _, p := range acc.brief.Promises {
			if p.Status == "fulfilled" {
				continue
			}
			if p.Status == "overdue" {
				overduePromiseCnt++
			}
			if p.Severity == "critical" {
				criticalPromiseCnt++
			}
			daysUntilDue, hasDue := daysUntil(refDate, p.DueDate)
			if p.Status == "overdue" || p.Severity == "critical" || p.Severity == "high" || (hasDue && daysUntilDue <= 7) {
				score := 65
				prio := "P1"
				if p.Status == "overdue" || p.Severity == "critical" {
					score += 30
					prio = "P0"
				} else if p.Severity == "high" {
					score += 15
				}
				if hasDue && daysUntilDue <= 3 {
					score += 12
				}
				todos = append(todos, PlaybookTodo{
					UrgencyScore: score,
					Priority:     prio,
					Category:     "open_promise",
					CustomerID:   acc.brief.CustomerID,
					CustomerName: acc.brief.CustomerName,
					Title:        fmt.Sprintf("兑现历史承诺：%s", p.Description),
					Action:       fmt.Sprintf("向 %s 确认并推进承诺「%s」，避免交接断档引发客户投诉。", acc.brief.CustomerName, p.Description),
					DueDate:      p.DueDate,
					SourceRefs:   []string{p.SourceRef},
				})
			}
		}

		// Generate next-week todos for overdue or high-value active orders.
		for _, ord := range acc.activeOrderItems {
			isOverdue := ord.OverdueDays > 0 || strings.EqualFold(ord.Status, "overdue")
			daysUntilDue, hasDue := daysUntil(refDate, ord.DueDate)
			if isOverdue || ord.AmountCents >= e.cfg.HighValueThresholdCents || (hasDue && daysUntilDue <= 7) {
				score := 60
				prio := "P1"
				if isOverdue {
					score += 25 + minInt(ord.OverdueDays, 30)
					prio = "P0"
				}
				if ord.AmountCents >= e.cfg.HighValueThresholdCents {
					score += 15
				}
				todos = append(todos, PlaybookTodo{
					UrgencyScore: score,
					Priority:     prio,
					Category:     "at_risk_order",
					CustomerID:   acc.brief.CustomerID,
					CustomerName: acc.brief.CustomerName,
					Title:        fmt.Sprintf("跟进在途订单：%s（%s）", ord.Title, formatMoneyCents(ord.AmountCents, ord.Currency)),
					Action:       fmt.Sprintf("核对订单 %s 生产/发货节点并向 %s 发送最新进度。", ord.ID, acc.brief.CustomerName),
					DueDate:      ord.DueDate,
					AmountCents:  ord.AmountCents,
					Currency:     ord.Currency,
					SourceRefs:   []string{fmt.Sprintf("在途订单 #%s", ord.ID)},
				})
			}
		}

		// Score customer overall urgency & value.
		score := tierScore(acc.brief.Tier)
		if acc.brief.AnnualValueCents > 0 {
			valPoints := int((acc.brief.AnnualValueCents * 25) / maxInt64(e.cfg.HighValueThresholdCents*2, 1))
			if valPoints > 25 {
				valPoints = 25
			}
			score += valPoints
		}
		switch acc.brief.HealthStatus {
		case "at_risk":
			score += 35
		case "attention":
			score += 18
		}
		if overdueAR > 0 {
			score += 30 + minInt(maxOverdueDays, 90)/3
			if overdueAR >= e.cfg.HighValueThresholdCents {
				score += 15
			}
		}
		score += overduePromiseCnt*20 + criticalPromiseCnt*15 + acc.brief.OpenPromisesCount*8
		score += acc.negativeCount*12 + acc.overdueOrderCnt*15 + acc.brief.ActiveOrdersCount*4

		acc.brief.UrgencyScore = score
		switch {
		case score >= 80 || acc.brief.HealthStatus == "at_risk" || overdueAR >= e.cfg.HighValueThresholdCents:
			acc.brief.RiskLevel = "高危"
		case score >= 45 || overdueAR > 0 || acc.brief.OpenPromisesCount > 0 || acc.brief.HealthStatus == "attention":
			acc.brief.RiskLevel = "关注"
		default:
			acc.brief.RiskLevel = "稳健"
		}

		if acc.brief.RiskLevel == "高危" && acc.negativeCount > 0 {
			refs := make([]string, 0, 2)
			for _, sn := range append(append([]CitedSnippet(nil), acc.brief.EmailSummaries...), acc.brief.MeetingNotes...) {
				if sn.Sentiment == "negative" {
					refs = append(refs, sn.SourceRef)
					if len(refs) >= 2 {
						break
					}
				}
			}
			if len(refs) == 0 {
				refs = []string{"客户风险档案"}
			}
			todos = append(todos, PlaybookTodo{
				UrgencyScore: 88,
				Priority:     "P0",
				Category:     "customer_followup",
				CustomerID:   acc.brief.CustomerID,
				CustomerName: acc.brief.CustomerName,
				Title:        fmt.Sprintf("高危客户安抚与对接人切换：%s", acc.brief.CustomerName),
				Action:       fmt.Sprintf("接任人与老员工/主管共同致电 %s，正式完成新对接人介绍并回应近期关切。", acc.brief.CustomerName),
				DueDate:      refDate.AddDate(0, 0, 2).Format("2006-01-02"),
				SourceRefs:   refs,
			})
		}

		sources := sortedMapKeys(acc.sourceSet)
		acc.brief.SourceCitations = sources
		for _, s := range sources {
			globalSources[s] = struct{}{}
		}
		briefs = append(briefs, acc.brief)
	}

	// Add pending approvals from linked plan into next-week urgent todos.
	for _, apr := range pendingApprovals {
		ref := fmt.Sprintf("待办审批 #%s", apr.ID)
		globalSources[ref] = struct{}{}
		score := 78
		prio := "P1"
		if daysUntilDue, ok := daysUntil(refDate, apr.DueDate); ok && daysUntilDue <= 3 {
			score = 92
			prio = "P0"
		}
		todos = append(todos, PlaybookTodo{
			UrgencyScore: score,
			Priority:     prio,
			Category:     "pending_approval",
			CustomerID:   apr.CustomerID,
			CustomerName: apr.CustomerName,
			Title:        fmt.Sprintf("尽快处理转交待办审批：%s", apr.Title),
			Action:       fmt.Sprintf("登录审批列表核查并处理「%s」（单号 %s），避免阻塞业务流转。", apr.Title, apr.ID),
			DueDate:      apr.DueDate,
			SourceRefs:   []string{ref},
		})
	}

	// Deterministic sort for customers: UrgencyScore DESC, OverdueAR DESC, AnnualValue DESC, CustomerID ASC.
	sort.Slice(briefs, func(i, j int) bool {
		if briefs[i].UrgencyScore != briefs[j].UrgencyScore {
			return briefs[i].UrgencyScore > briefs[j].UrgencyScore
		}
		if briefs[i].OverdueReceivableCents != briefs[j].OverdueReceivableCents {
			return briefs[i].OverdueReceivableCents > briefs[j].OverdueReceivableCents
		}
		if briefs[i].AnnualValueCents != briefs[j].AnnualValueCents {
			return briefs[i].AnnualValueCents > briefs[j].AnnualValueCents
		}
		return briefs[i].CustomerID < briefs[j].CustomerID
	})

	// Deterministic sort for top next-week todos.
	sort.Slice(todos, func(i, j int) bool {
		if todos[i].UrgencyScore != todos[j].UrgencyScore {
			return todos[i].UrgencyScore > todos[j].UrgencyScore
		}
		if todos[i].DueDate != todos[j].DueDate {
			if todos[i].DueDate == "" {
				return false
			}
			if todos[j].DueDate == "" {
				return true
			}
			return todos[i].DueDate < todos[j].DueDate
		}
		if todos[i].CustomerID != todos[j].CustomerID {
			return todos[i].CustomerID < todos[j].CustomerID
		}
		return todos[i].Title < todos[j].Title
	})
	if len(todos) > topLimit {
		todos = todos[:topLimit]
	}
	for i := range todos {
		todos[i].Rank = i + 1
	}

	res := &PlaybookResult{
		PlaybookID:        newPrefixedID("pbk"),
		PlanID:            planID,
		GeneratedAt:       now,
		ReferenceDate:     refDateStr,
		FromEmployee:      fromEmp,
		ToEmployee:        toEmp,
		CustomerCount:     len(briefs),
		TotalSourcesCited: len(globalSources),
		Customers:         briefs,
		TopNextWeekTodos:  todos,
	}
	res.Markdown = renderPlaybookMarkdown(res)
	res.ContentSHA256 = sha256Hex([]byte(res.Markdown))

	// If bound to a plan and caller has write authorization, attach playbook and append audit trail entry.
	canPersist := true
	if p, ok := extsdk.PrincipalFromContext(ctx); ok {
		canPersist = appstorekit.RequireWriteAccess(p) == nil
	}
	if planID != "" && canPersist {
		_ = e.store.Mutate(ctx, scope, func(plans map[string]*HandoverPlan, _ map[string]*LiveAssetState) error {
			p, ok := plans[planID]
			if !ok {
				return nil
			}
			p.Playbook = res
			p.UpdatedAt = now
			appendAuditEvent(p, "playbook.generated", firstNonEmpty(toEmp.ID, "system"), now,
				fmt.Sprintf("已汇编《客户交接手册》：覆盖 %d 家客户、%d 条下周最紧迫待办、引用 %d 处原文来源", res.CustomerCount, len(res.TopNextWeekTodos), res.TotalSourcesCited),
				map[string]any{
					"playbook_id":    res.PlaybookID,
					"customer_count": res.CustomerCount,
					"todo_count":     len(res.TopNextWeekTodos),
					"sources_cited":  res.TotalSourcesCited,
					"content_sha256": res.ContentSHA256,
				},
			)
			return nil
		})
	}

	return res, nil
}

func renderPlaybookMarkdown(res *PlaybookResult) string {
	var b strings.Builder
	b.WriteString("# 《客户交接手册》\n\n")
	b.WriteString(fmt.Sprintf("- **交出人**：%s\n", firstNonEmpty(res.FromEmployee.displayName(), "未指定")))
	b.WriteString(fmt.Sprintf("- **接任人**：%s\n", firstNonEmpty(res.ToEmployee.displayName(), "未指定")))
	if res.PlanID != "" {
		b.WriteString(fmt.Sprintf("- **关联交接单**：`%s`\n", res.PlanID))
	}
	b.WriteString(fmt.Sprintf("- **基准日期**：%s\n", res.ReferenceDate))
	b.WriteString(fmt.Sprintf("- **覆盖客户数**：%d 家｜**引用原文来源**：%d 处\n\n", res.CustomerCount, res.TotalSourcesCited))

	// Section 1: Next-week top urgent todos
	b.WriteString("## 一、接任人下周最紧迫 Top 待办清单\n\n")
	if len(res.TopNextWeekTodos) == 0 {
		b.WriteString("暂无紧急待办事项，可按常规节奏完成客户对接通知。\n\n")
	} else {
		for _, td := range res.TopNextWeekTodos {
			due := td.DueDate
			if due == "" {
				due = "下周内尽快"
			}
			custLabel := td.CustomerName
			if custLabel == "" {
				custLabel = "通用交接事项"
			}
			b.WriteString(fmt.Sprintf("%d. **[%s] %s**（客户：%s｜截止：%s）\n", td.Rank, td.Priority, td.Title, custLabel, due))
			b.WriteString(fmt.Sprintf("   - **建议动作**：%s\n", td.Action))
			b.WriteString(fmt.Sprintf("   - **原文来源**：`[来源: %s]`\n", strings.Join(td.SourceRefs, "；")))
		}
		b.WriteString("\n")
	}

	// Section 2: Prioritized customer overview table
	b.WriteString("## 二、客户交接优先级总览（按价值与紧急度排序）\n\n")
	if len(res.Customers) > 0 {
		b.WriteString("| 排序 | 客户名称 | 等级 | 风险评估 | 紧急度 | 年合作额 | 逾期应收 | 在途订单 | 未兑现承诺 |\n")
		b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for idx, c := range res.Customers {
			annualStr := "-"
			if c.AnnualValueCents > 0 {
				annualStr = formatMoneyCents(c.AnnualValueCents, c.Currency)
			}
			overdueStr := "-"
			if c.OverdueReceivableCents > 0 {
				overdueStr = formatMoneyCents(c.OverdueReceivableCents, c.Currency)
			}
			b.WriteString(fmt.Sprintf("| %d | %s | %s | %s | %d | %s | %s | %d | %d |\n",
				idx+1, escapeMarkdownCell(c.CustomerName), c.Tier, c.RiskLevel, c.UrgencyScore,
				annualStr, overdueStr, c.ActiveOrdersCount, c.OpenPromisesCount))
		}
		b.WriteString("\n")
	}

	// Section 3: Detailed per-customer handover chapters
	b.WriteString("## 三、重点客户逐户交接作战档案\n\n")
	for idx, c := range res.Customers {
		b.WriteString(fmt.Sprintf("### %d. %s（%s级｜%s｜紧急度 %d）\n\n", idx+1, c.CustomerName, c.Tier, c.RiskLevel, c.UrgencyScore))
		if c.ContactSummary != "" {
			b.WriteString(fmt.Sprintf("- **核心联系人**：%s\n", c.ContactSummary))
		}
		if c.AnnualValueCents > 0 {
			b.WriteString(fmt.Sprintf("- **预估年合作额**：%s\n", formatMoneyCents(c.AnnualValueCents, c.Currency)))
		}
		if c.OpenReceivableCents > 0 {
			b.WriteString(fmt.Sprintf("- **未结应收账款**：%s（其中逾期：%s）\n",
				formatMoneyCents(c.OpenReceivableCents, c.Currency),
				formatMoneyCents(c.OverdueReceivableCents, c.Currency)))
		}
		if c.Notes != "" {
			b.WriteString(fmt.Sprintf("- **客户背景备注**：%s\n", c.Notes))
		}

		if len(c.Promises) > 0 {
			b.WriteString("\n**未兑现承诺与待跟进约定：**\n")
			for _, p := range c.Promises {
				if p.Status == "fulfilled" {
					continue
				}
				due := firstNonEmpty(p.DueDate, "待确认")
				b.WriteString(fmt.Sprintf("- [%s] %s（截止：%s，状态：%s）`[来源: %s]`\n",
					strings.ToUpper(p.Severity), p.Description, due, promiseStatusLabel(p.Status), p.SourceRef))
			}
		}

		if len(c.Receivables) > 0 {
			b.WriteString("\n**账款明细：**\n")
			for _, r := range c.Receivables {
				line := fmt.Sprintf("- 账单 `%s`：%s（到期日：%s，状态：%s",
					r.InvoiceID, formatMoneyCents(r.AmountCents, r.Currency), firstNonEmpty(r.DueDate, "未填写"), r.Status)
				if r.OverdueDays > 0 {
					line += fmt.Sprintf("，已逾期 %d 天", r.OverdueDays)
				}
				line += fmt.Sprintf("）`[来源: %s]`\n", r.SourceRef)
				b.WriteString(line)
			}
		}

		if len(c.EmailSummaries) > 0 {
			b.WriteString("\n**历史邮件摘要：**\n")
			for _, em := range c.EmailSummaries {
				b.WriteString(formatSnippetMarkdown(em))
			}
		}
		if len(c.MeetingNotes) > 0 {
			b.WriteString("\n**会议纪要要点：**\n")
			for _, mt := range c.MeetingNotes {
				b.WriteString(formatSnippetMarkdown(mt))
			}
		}
		if len(c.OrderNotes) > 0 {
			b.WriteString("\n**在途单据与备注：**\n")
			for _, on := range c.OrderNotes {
				b.WriteString(formatSnippetMarkdown(on))
			}
		}
		if len(c.OtherNotes) > 0 {
			b.WriteString("\n**其他沟通记录：**\n")
			for _, ot := range c.OtherNotes {
				b.WriteString(formatSnippetMarkdown(ot))
			}
		}

		b.WriteString("\n")
	}

	return b.String()
}

func formatSnippetMarkdown(sn CitedSnippet) string {
	var parts []string
	if sn.Date != "" {
		parts = append(parts, sn.Date)
	}
	if sn.Title != "" {
		parts = append(parts, fmt.Sprintf("**%s**", sn.Title))
	}
	prefix := ""
	if len(parts) > 0 {
		prefix = strings.Join(parts, " ") + "："
	}
	line := fmt.Sprintf("- %s%s `[来源: %s]`\n", prefix, sn.Summary, sn.SourceRef)
	for _, kp := range sn.KeyPoints {
		if t := strings.TrimSpace(kp); t != "" {
			line += fmt.Sprintf("  - %s\n", t)
		}
	}
	return line
}

func formatContactSummary(cp CustomerProfile) string {
	parts := make([]string, 0, 4)
	if s := strings.TrimSpace(cp.ContactName); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(cp.ContactRole); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(cp.ContactPhone); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(cp.ContactEmail); s != "" {
		parts = append(parts, s)
	}
	return strings.Join(parts, " / ")
}

func tierScore(tier string) int {
	switch strings.ToUpper(strings.TrimSpace(tier)) {
	case "S", "VIP", "STRATEGIC":
		return 40
	case "A", "KEY":
		return 25
	case "B", "STANDARD":
		return 12
	default:
		return 5
	}
}

func sourceTypeLabel(st string) string {
	switch st {
	case "email":
		return "邮件"
	case "meeting":
		return "会议纪要"
	case "order_note":
		return "订单备注"
	case "chat":
		return "沟通记录"
	case "support_ticket":
		return "工单记录"
	default:
		return "业务记录"
	}
}

func promiseStatusLabel(s string) string {
	switch s {
	case "overdue":
		return "已超期"
	case "in_progress":
		return "推进中"
	case "fulfilled":
		return "已兑现"
	default:
		return "待兑现"
	}
}

func daysUntil(refDate time.Time, dueDate string) (int, bool) {
	s := strings.TrimSpace(dueDate)
	if s == "" {
		return 0, false
	}
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		return 0, false
	}
	return int(d.UTC().Sub(refDate).Hours() / 24), true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func escapeMarkdownCell(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "|", "\\|")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
