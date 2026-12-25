package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// ExportMatrix renders a MatrixTask into RFC 4180 UTF-8 BOM CSV, structured JSON, or Markdown.
func ExportMatrix(task *MatrixTask, in ExportInput) (*ExportResult, error) {
	format := strings.ToLower(strings.TrimSpace(in.Format))
	if format == "" {
		format = "csv"
	}
	if format == "md" {
		format = "markdown"
	}

	includeProv := true
	if in.IncludeProvenance != nil {
		includeProv = *in.IncludeProvenance
	}
	includeAudit := true
	if in.IncludeAudit != nil {
		includeAudit = *in.IncludeAudit
	}

	var (
		raw        []byte
		mimeType   string
		ext        string
		hasUTF8BOM bool
		err        error
	)

	switch format {
	case "csv":
		raw, err = renderCSV(task, includeProv)
		mimeType = "text/csv; charset=utf-8"
		ext = ".csv"
		hasUTF8BOM = true
	case "json":
		raw, err = renderJSON(task, includeAudit)
		mimeType = "application/json; charset=utf-8"
		ext = ".json"
	case "markdown":
		raw = renderMarkdown(task, includeProv, includeAudit)
		mimeType = "text/markdown; charset=utf-8"
		ext = ".md"
	default:
		return nil, fmt.Errorf("unsupported export format %q: expected csv, json, or markdown", in.Format)
	}
	if err != nil {
		return nil, err
	}

	filename := strings.TrimSpace(in.Filename)
	if filename == "" {
		safeID := sanitizeFilename(task.MatrixID)
		if safeID == "" {
			safeID = "matrix"
		}
		filename = safeID + ext
	} else if !strings.HasSuffix(strings.ToLower(filename), ext) {
		filename += ext
	}

	sum := sha256.Sum256(raw)
	return &ExportResult{
		MatrixID:      task.MatrixID,
		Format:        format,
		Filename:      filename,
		MimeType:      mimeType,
		HasUTF8BOM:    hasUTF8BOM,
		SizeBytes:     len(raw),
		SHA256:        hex.EncodeToString(sum[:]),
		Content:       string(raw),
		ContentBase64: base64.StdEncoding.EncodeToString(raw),
	}, nil
}

func renderCSV(task *MatrixTask, includeProvenance bool) ([]byte, error) {
	var buf bytes.Buffer
	buf.Write(utf8BOM)

	w := csv.NewWriter(&buf)
	w.UseCRLF = true // Strict RFC 4180 CRLF line endings.

	headers := make([]string, 0, 3+len(task.Columns)*3)
	headers = append(headers, "DocID", "Filename", "RiskLevel")
	for _, col := range task.Columns {
		title := col.DisplayTitle()
		headers = append(headers, title)
		if includeProvenance {
			headers = append(headers, title+" (Page)", title+" (Source Snippet)")
		}
	}
	if err := w.Write(headers); err != nil {
		return nil, err
	}

	for _, row := range task.Rows {
		rec := make([]string, 0, len(headers))
		rec = append(rec, row.DocID, row.Filename, row.RiskLevel)
		for _, col := range task.Columns {
			cell := row.Cells[col.Key]
			if cell == nil || !cell.Found {
				rec = append(rec, "")
				if includeProvenance {
					rec = append(rec, "", "")
				}
				continue
			}
			rec = append(rec, cell.Value)
			if includeProvenance {
				pageStr := ""
				if cell.PageNumber > 0 {
					pageStr = fmt.Sprintf("P%d [%d:%d]", cell.PageNumber, cell.CharStart, cell.CharEnd)
				}
				rec = append(rec, pageStr, cell.SourceSnippet)
			}
		}
		if err := w.Write(rec); err != nil {
			return nil, err
		}
	}

	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func renderJSON(task *MatrixTask, includeAudit bool) ([]byte, error) {
	cp := task.Clone()
	if !includeAudit {
		cp.LastAudit = nil
	}
	return json.MarshalIndent(cp, "", "  ")
}

func renderMarkdown(task *MatrixTask, includeProvenance, includeAudit bool) []byte {
	var sb strings.Builder
	sb.WriteString("# ")
	sb.WriteString(task.Name)
	sb.WriteString("\n\n")
	sb.WriteString(fmt.Sprintf("- **Matrix ID**: `%s`\n", task.MatrixID))
	sb.WriteString(fmt.Sprintf("- **Documents**: %d | **Columns**: %d | **Extracted Cells**: %d / %d\n\n",
		task.Stats.DocumentCount, task.Stats.ColumnCount, task.Stats.ExtractedCells, task.Stats.TotalCells))

	// Main comparison table.
	sb.WriteString("## 对照表总览 / Comparison Matrix\n\n")
	sb.WriteString("| 文档 (Document) | 风险等级 (Risk) |")
	for _, col := range task.Columns {
		sb.WriteString(" ")
		sb.WriteString(escapeMarkdownCell(col.DisplayTitle()))
		sb.WriteString(" |")
	}
	sb.WriteString("\n| --- | --- |")
	for range task.Columns {
		sb.WriteString(" --- |")
	}
	sb.WriteString("\n")

	for _, row := range task.Rows {
		sb.WriteString("| ")
		sb.WriteString(escapeMarkdownCell(row.Filename))
		sb.WriteString(" | ")
		sb.WriteString(formatRiskBadge(row.RiskLevel))
		sb.WriteString(" |")
		for _, col := range task.Columns {
			cell := row.Cells[col.Key]
			sb.WriteString(" ")
			if cell == nil || !cell.Found {
				sb.WriteString("—")
			} else {
				val := escapeMarkdownCell(cell.Value)
				if cell.PageNumber > 0 {
					val += fmt.Sprintf(" *(P%d)*", cell.PageNumber)
				}
				sb.WriteString(val)
			}
			sb.WriteString(" |")
		}
		sb.WriteString("\n")
	}

	// Comparison & red-line risk section.
	if includeAudit && task.LastAudit != nil {
		audit := task.LastAudit
		sb.WriteString("\n## 跨文档比对与风险红线 / Cross-Document Audit\n\n")
		sb.WriteString(fmt.Sprintf("- **Findings**: %d (High: %d, Medium: %d, Low: %d) | **Outliers**: %d | **Inconsistent Columns**: %d\n\n",
			audit.Summary.TotalFindings,
			audit.Summary.HighRiskCount,
			audit.Summary.MediumRiskCount,
			audit.Summary.LowRiskCount,
			audit.Summary.OutlierCount,
			audit.Summary.InconsistentColumns,
		))

		for _, cc := range audit.ColumnComparisons {
			if cc.Min != nil && cc.Max != nil && cc.NumericCount >= 2 {
				sb.WriteString(fmt.Sprintf("- **%s**: 最低 `%s` (%s, P%d) | 最高 `%s` (%s, P%d)",
					cc.ColumnTitle,
					cc.Min.Value, cc.Min.Filename, cc.Min.PageNumber,
					cc.Max.Value, cc.Max.Filename, cc.Max.PageNumber,
				))
				if cc.Mean != nil {
					sb.WriteString(fmt.Sprintf(" | 均值 `%.2f`", *cc.Mean))
				}
				sb.WriteString("\n")
				for _, out := range cc.Outliers {
					sb.WriteString(fmt.Sprintf("  - 异常偏离 (%s): `%s` (%s, P%d, 偏离同伴均值 %+.1f%%)\n",
						out.Direction, out.Value, out.Filename, out.PageNumber, out.DeviationPct))
				}
			}
			if cc.Inconsistent && cc.InconsistencySummary != "" {
				sb.WriteString(fmt.Sprintf("- **%s 条款不一致**: %s\n", cc.ColumnTitle, cc.InconsistencySummary))
			}
		}

		if len(audit.RiskFindings) > 0 {
			sb.WriteString("\n### 红线风险明细 / Red-Line Findings\n\n")
			for _, f := range audit.RiskFindings {
				loc := ""
				if f.PageNumber > 0 {
					loc = fmt.Sprintf(" (P%d [%d:%d])", f.PageNumber, f.CharStart, f.CharEnd)
				}
				sb.WriteString(fmt.Sprintf("- **[%s] %s · %s**%s: %s",
					strings.ToUpper(f.Severity), f.Filename, f.RuleName, loc, f.Message))
				if f.SourceSnippet != "" {
					sb.WriteString(fmt.Sprintf(" — 原文: `%s`", escapeMarkdownCell(f.SourceSnippet)))
				}
				sb.WriteString("\n")
			}
		}
	}

	// Verbatim source excerpts section.
	if includeProvenance {
		sb.WriteString("\n## 原文摘录与页码定位 / Verbatim Source Excerpts\n\n")
		for _, row := range task.Rows {
			sb.WriteString(fmt.Sprintf("### %s (`%s`)\n\n", row.Filename, row.DocID))
			for _, col := range task.Columns {
				cell := row.Cells[col.Key]
				if cell == nil || !cell.Found {
					sb.WriteString(fmt.Sprintf("- **%s**: *(未找到 / Not found)*\n", col.DisplayTitle()))
					continue
				}
				sb.WriteString(fmt.Sprintf("- **%s**: `%s` (第 %d 页, 字符 %d-%d, 置信度 %.0f%%)\n",
					col.DisplayTitle(), escapeMarkdownCell(cell.Value),
					cell.PageNumber, cell.CharStart, cell.CharEnd, cell.Confidence*100))
				if cell.SourceSnippet != "" {
					sb.WriteString(fmt.Sprintf("  > %s\n", strings.ReplaceAll(cell.SourceSnippet, "\n", " ")))
				}
			}
			sb.WriteString("\n")
		}
	}

	return []byte(sb.String())
}

func formatRiskBadge(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case RiskHigh:
		return "HIGH / 高风险"
	case RiskMedium:
		return "MEDIUM / 中风险"
	case RiskLow:
		return "LOW / 低风险"
	default:
		return "NONE / 正常"
	}
}

func escapeMarkdownCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.TrimSpace(s)
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
