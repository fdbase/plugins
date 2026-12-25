package main

import (
	"fmt"
	"strings"
	"time"
)

// RenderBoardICS generates a standards-compliant RFC 5545 iCalendar (`text/calendar`)
// stream containing a board's milestones and dated work items.
func RenderBoardICS(board *Board, milestones []Milestone, items []WorkItem, now time.Time) string {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	dtStamp := now.UTC().Format("20060102T150405Z")

	var b strings.Builder
	writeICSLine(&b, "BEGIN:VCALENDAR")
	writeICSLine(&b, "VERSION:2.0")
	writeICSLine(&b, "PRODID:-//FDBase//ext-pm 1.0.0//EN")
	writeICSLine(&b, "CALSCALE:GREGORIAN")
	writeICSLine(&b, "METHOD:PUBLISH")
	if board != nil {
		writeICSLine(&b, "X-WR-CALNAME:"+escapeICSText(fmt.Sprintf("FDBase PM - %s (%s)", board.Name, board.KeyPrefix)))
	}

	for _, ms := range milestones {
		if ms.DeletedAt != nil || ms.Status == "cancelled" {
			continue
		}
		t, err := time.Parse("2006-01-02", ms.TargetDate)
		if err != nil {
			continue
		}
		dtStart := t.Format("20060102")
		dtEnd := t.AddDate(0, 0, 1).Format("20060102")
		writeICSLine(&b, "BEGIN:VEVENT")
		writeICSLine(&b, fmt.Sprintf("UID:milestone-%s@ext-pm.fdbase", ms.ID))
		writeICSLine(&b, "DTSTAMP:"+dtStamp)
		writeICSLine(&b, "DTSTART;VALUE=DATE:"+dtStart)
		writeICSLine(&b, "DTEND;VALUE=DATE:"+dtEnd)
		writeICSLine(&b, "SUMMARY:"+escapeICSText("[Milestone] "+ms.Title))
		desc := fmt.Sprintf("Status: %s\\nProgress: %.0f%%", ms.Status, ms.ProgressPct)
		if ms.Description != "" {
			desc += "\\n" + escapeICSText(ms.Description)
		}
		writeICSLine(&b, "DESCRIPTION:"+desc)
		writeICSLine(&b, "CATEGORIES:MILESTONE,FDBASE_PM")
		writeICSLine(&b, "END:VEVENT")
	}

	for _, it := range items {
		if it.DeletedAt != nil || it.StatusCategory == StatusCancelled || it.DueDate == "" {
			continue
		}
		due, err := time.Parse("2006-01-02", it.DueDate)
		if err != nil {
			continue
		}
		start := due
		if it.StartDate != "" {
			if parsedStart, sErr := time.Parse("2006-01-02", it.StartDate); sErr == nil && !parsedStart.After(due) {
				start = parsedStart
			}
		}
		dtStart := start.Format("20060102")
		dtEnd := due.AddDate(0, 0, 1).Format("20060102")
		writeICSLine(&b, "BEGIN:VEVENT")
		writeICSLine(&b, fmt.Sprintf("UID:item-%s@ext-pm.fdbase", it.ID))
		writeICSLine(&b, "DTSTAMP:"+dtStamp)
		writeICSLine(&b, "DTSTART;VALUE=DATE:"+dtStart)
		writeICSLine(&b, "DTEND;VALUE=DATE:"+dtEnd)
		writeICSLine(&b, "SUMMARY:"+escapeICSText(fmt.Sprintf("[%s][%s] %s", it.ItemKey, it.Priority, it.Title)))
		desc := fmt.Sprintf("Key: %s\\nStatus: %s\\nPriority: %s", it.ItemKey, it.StatusCategory, it.Priority)
		if it.AssigneeID != "" {
			desc += "\\nAssignee: " + escapeICSText(it.AssigneeID)
		}
		if len(it.LinkedURIs) > 0 {
			desc += "\\nEvidence: " + escapeICSText(strings.Join(it.LinkedURIs, ", "))
		}
		writeICSLine(&b, "DESCRIPTION:"+desc)
		writeICSLine(&b, "CATEGORIES:WORK_ITEM,FDBASE_PM")
		writeICSLine(&b, "END:VEVENT")
	}

	writeICSLine(&b, "END:VCALENDAR")
	return b.String()
}

func escapeICSText(s string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`;`, `\;`,
		`,`, `\,`,
		"\r\n", `\n`,
		"\n", `\n`,
		"\r", `\n`,
	)
	return r.Replace(s)
}

// writeICSLine folds long lines to <= 75 octets per RFC 5545 Section 3.1 with CRLF endings.
func writeICSLine(b *strings.Builder, line string) {
	const maxOctets = 75
	if len(line) <= maxOctets {
		b.WriteString(line)
		b.WriteString("\r\n")
		return
	}
	first := true
	for len(line) > 0 {
		limit := maxOctets
		if !first {
			limit = maxOctets - 1 // account for leading space
		}
		if len(line) <= limit {
			if !first {
				b.WriteByte(' ')
			}
			b.WriteString(line)
			b.WriteString("\r\n")
			break
		}
		// Avoid splitting mid-UTF-8 rune.
		cut := limit
		for cut > 0 && (line[cut]&0xC0) == 0x80 {
			cut--
		}
		if cut == 0 {
			cut = limit
		}
		if !first {
			b.WriteByte(' ')
		}
		b.WriteString(line[:cut])
		b.WriteString("\r\n")
		line = line[cut:]
		first = false
	}
}
