package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	PresetCorpStandard   = "corp_standard"
	PresetGovRedhead     = "gov_redhead"
	PresetBidProposal    = "bid_proposal"
	PresetFinancialBrief = "financial_brief"
)

// PresetSpecMetadata describes a built-in corporate document preset.
type PresetSpecMetadata struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	NameZH           string   `json:"name_zh"`
	Description      string   `json:"description"`
	SupportedFormats []string `json:"supported_formats"`
	AccentColor      string   `json:"accent_color"`
}

// PresetTableSpec defines a structured table within a corporate preset document.
type PresetTableSpec struct {
	Caption string     `json:"caption,omitempty"`
	Headers []string   `json:"headers"`
	Rows    [][]string `json:"rows"`
}

// PresetSectionSpec defines a structured section within a corporate preset document.
type PresetSectionSpec struct {
	Heading    string           `json:"heading"`
	Paragraphs []string         `json:"paragraphs,omitempty"`
	Bullets    []string         `json:"bullets,omitempty"`
	Table      *PresetTableSpec `json:"table,omitempty"`
	Callout    string           `json:"callout,omitempty"`
}

// PresetKPICard defines an executive KPI card for financial_brief.
type PresetKPICard struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Delta string `json:"delta,omitempty"`
	Note  string `json:"note,omitempty"`
}

// PresetPricingItem defines a commercial pricing line item for bid_proposal.
type PresetPricingItem struct {
	Item      string `json:"item"`
	Spec      string `json:"spec,omitempty"`
	Qty       string `json:"qty,omitempty"`
	UnitPrice string `json:"unit_price,omitempty"`
	Subtotal  string `json:"subtotal,omitempty"`
}

// RenderPresetDocRequest defines inputs for office.render_preset_doc.
type RenderPresetDocRequest struct {
	Preset         string              `json:"preset"`
	Format         string              `json:"format,omitempty"` // "both" (default) | "typst" | "docx"
	CompilePDF     bool                `json:"compile_pdf,omitempty"`
	Filename       string              `json:"filename,omitempty"`
	PageSize       string              `json:"page_size,omitempty"`
	FontFamily     string              `json:"font_family,omitempty"`
	AccentColor    string              `json:"accent_color,omitempty"`
	Title          string              `json:"title,omitempty"`
	Subtitle       string              `json:"subtitle,omitempty"`
	DocCode        string              `json:"doc_code,omitempty"`
	Version        string              `json:"version,omitempty"`
	Department     string              `json:"department,omitempty"`
	Author         string              `json:"author,omitempty"`
	Date           string              `json:"date,omitempty"`
	Classification string              `json:"classification,omitempty"`
	HeaderText     string              `json:"header_text,omitempty"`
	FooterText     string              `json:"footer_text,omitempty"`
	Summary        string              `json:"summary,omitempty"`
	Callout        string              `json:"callout,omitempty"`
	Sections       []PresetSectionSpec `json:"sections,omitempty"`

	// gov_redhead specific fields (GB/T 9704 official red-header document)
	IssuingOrg  string   `json:"issuing_org,omitempty"`
	DocNumber   string   `json:"doc_number,omitempty"`
	Signer      string   `json:"signer,omitempty"`
	Urgency     string   `json:"urgency,omitempty"`
	Secrecy     string   `json:"secrecy,omitempty"`
	Addressee   string   `json:"addressee,omitempty"`
	Attachments []string `json:"attachments,omitempty"`
	CCOrgs      []string `json:"cc_orgs,omitempty"`
	StampOrg    string   `json:"stamp_org,omitempty"`

	// bid_proposal specific fields (enterprise/government tender bid)
	ProjectName    string              `json:"project_name,omitempty"`
	TenderCode     string              `json:"tender_code,omitempty"`
	BidderName     string              `json:"bidder_name,omitempty"`
	LegalRep       string              `json:"legal_rep,omitempty"`
	ValidityDays   string              `json:"validity_days,omitempty"`
	Qualifications []string            `json:"qualifications,omitempty"`
	Currency       string              `json:"currency,omitempty"`
	PricingItems   []PresetPricingItem `json:"pricing_items,omitempty"`
	GrandTotal     string              `json:"grand_total,omitempty"`
	DeliveryTerms  string              `json:"delivery_terms,omitempty"`
	Warranty       string              `json:"warranty,omitempty"`

	// financial_brief specific fields (quarterly executive financial report)
	Period         string           `json:"period,omitempty"`
	CompanyName    string           `json:"company_name,omitempty"`
	KPICards       []PresetKPICard  `json:"kpi_cards,omitempty"`
	FinancialTable *PresetTableSpec `json:"financial_table,omitempty"`
	RiskAlerts     []string         `json:"risk_alerts,omitempty"`
	Outlook        string           `json:"outlook,omitempty"`

	// Optional metadata key/value convenience overrides
	Metadata map[string]string `json:"metadata,omitempty"`
}

// RenderPresetDocResult holds the generated Typst source, OOXML .docx bytes, and optional PDF bytes.
type RenderPresetDocResult struct {
	Preset            string `json:"preset"`
	Format            string `json:"format"`
	TypstFilename     string `json:"typst_filename,omitempty"`
	TypstSource       string `json:"typst_source,omitempty"`
	TypstSourceSHA256 string `json:"typst_source_sha256,omitempty"`
	DocxFilename      string `json:"docx_filename,omitempty"`
	DocxSHA256        string `json:"docx_sha256,omitempty"`
	DocxSizeBytes     int    `json:"docx_size_bytes,omitempty"`
	DocxBytes         []byte `json:"-"`
	PDFFilename       string `json:"pdf_filename,omitempty"`
	PDFCompiled       bool   `json:"pdf_compiled,omitempty"`
	TypstAvailable    bool   `json:"typst_available,omitempty"`
	PDFBytes          []byte `json:"-"`
	InstallHint       string `json:"install_hint,omitempty"`
}

// ListPresetSpecs returns metadata for all 4 built-in corporate document master presets.
func ListPresetSpecs() []PresetSpecMetadata {
	return []PresetSpecMetadata{
		{
			ID:               PresetCorpStandard,
			Name:             "Corporate Standard Document",
			NameZH:           "企业规范文档",
			Description:      "Structured enterprise SOP/specification template with document control header, version table, numbered chapters, tables, and callouts.",
			SupportedFormats: []string{"typst", "docx", "both"},
			AccentColor:      "1D4ED8",
		},
		{
			ID:               PresetGovRedhead,
			Name:             "Official Red-Header Notice (GB/T 9704)",
			NameZH:           "红头公文规范",
			Description:      "Formal Chinese official notice layout featuring red masthead, document number, signer, double red separator rule, addressee, attachments, and cc block.",
			SupportedFormats: []string{"typst", "docx", "both"},
			AccentColor:      "C8102E",
		},
		{
			ID:               PresetBidProposal,
			Name:             "Enterprise / Government Bid Proposal",
			NameZH:           "政企投标书",
			Description:      "Complete tender response master with formal cover page, qualification & track-record chapter, technical proposal sections, and commercial pricing schedule.",
			SupportedFormats: []string{"typst", "docx", "both"},
			AccentColor:      "0F4C81",
		},
		{
			ID:               PresetFinancialBrief,
			Name:             "Quarterly Operating Financial Brief",
			NameZH:           "季度经营财报简报",
			Description:      "Executive quarterly business & financial brief with KPI metric strip, revenue/P&L breakdown table, risk callouts, and next-quarter outlook.",
			SupportedFormats: []string{"typst", "docx", "both"},
			AccentColor:      "0F766E",
		},
	}
}

// RenderPresetDocument builds publication-grade Typst (.typ) source and/or a valid OOXML .docx
// corporate master document for one of the 4 built-in presets.
func RenderPresetDocument(ctx context.Context, req RenderPresetDocRequest, typstOpts TypstExecOptions) (*RenderPresetDocResult, error) {
	preset := strings.ToLower(strings.TrimSpace(req.Preset))
	switch preset {
	case PresetCorpStandard, PresetGovRedhead, PresetBidProposal, PresetFinancialBrief:
	default:
		return nil, fmt.Errorf("unsupported preset %q: must be one of %s, %s, %s, %s",
			req.Preset, PresetCorpStandard, PresetGovRedhead, PresetBidProposal, PresetFinancialBrief)
	}

	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = "both"
	}
	switch format {
	case "both", "typst", "docx":
	default:
		return nil, fmt.Errorf("unsupported format %q: must be both, typst, or docx", req.Format)
	}

	norm := normalizePresetRequest(preset, req)
	stem := sanitizePresetFilenameStem(norm.Filename, preset)

	res := &RenderPresetDocResult{
		Preset: preset,
		Format: format,
	}

	if format == "both" || format == "typst" {
		typSrc, err := buildPresetTypst(norm)
		if err != nil {
			return nil, err
		}
		if err := ValidateSafeTypstSource(typSrc); err != nil {
			return nil, err
		}
		res.TypstFilename = stem + ".typ"
		res.TypstSource = typSrc
		res.TypstSourceSHA256 = sha256Hex([]byte(typSrc))

		if norm.CompilePDF {
			binPath, avail, err := resolveTypstBinary(typstOpts.TypstBin)
			if err != nil {
				return nil, err
			}
			res.TypstAvailable = avail
			if avail {
				pdfBytes, err := compileTypstInSandbox(ctx, binPath, typSrc, typstOpts)
				if err != nil {
					return nil, err
				}
				res.PDFCompiled = true
				res.PDFBytes = pdfBytes
				res.PDFFilename = stem + ".pdf"
			} else {
				res.InstallHint = typstInstallHint
			}
		}
	}

	if format == "both" || format == "docx" {
		docxBytes, err := buildPresetDocx(norm)
		if err != nil {
			return nil, err
		}
		res.DocxFilename = stem + ".docx"
		res.DocxBytes = docxBytes
		res.DocxSizeBytes = len(docxBytes)
		res.DocxSHA256 = sha256Hex(docxBytes)
	}

	return res, nil
}

func normalizePresetRequest(preset string, req RenderPresetDocRequest) RenderPresetDocRequest {
	n := req
	n.Preset = preset
	if n.Metadata != nil {
		applyMeta := func(dst *string, keys ...string) {
			if strings.TrimSpace(*dst) != "" {
				return
			}
			for _, k := range keys {
				if v := strings.TrimSpace(n.Metadata[k]); v != "" {
					*dst = v
					return
				}
			}
		}
		applyMeta(&n.Title, "title")
		applyMeta(&n.Subtitle, "subtitle")
		applyMeta(&n.DocCode, "doc_code", "code")
		applyMeta(&n.Version, "version")
		applyMeta(&n.Department, "department", "org")
		applyMeta(&n.Author, "author")
		applyMeta(&n.Date, "date", "issue_date")
		applyMeta(&n.IssuingOrg, "issuing_org")
		applyMeta(&n.DocNumber, "doc_number")
		applyMeta(&n.Signer, "signer")
		applyMeta(&n.Addressee, "addressee")
		applyMeta(&n.ProjectName, "project_name")
		applyMeta(&n.TenderCode, "tender_code")
		applyMeta(&n.BidderName, "bidder_name")
		applyMeta(&n.Period, "period")
		applyMeta(&n.CompanyName, "company_name")
	}

	if strings.TrimSpace(n.Date) == "" {
		n.Date = time.Now().UTC().Format("2006-01-02")
	}

	switch preset {
	case PresetCorpStandard:
		n.AccentColor = sanitizeHexColor(n.AccentColor, "1D4ED8")
		if strings.TrimSpace(n.Title) == "" {
			n.Title = "企业标准操作规范（SOP）"
		}
		if strings.TrimSpace(n.DocCode) == "" {
			n.DocCode = "CORP-SOP-001"
		}
		if strings.TrimSpace(n.Version) == "" {
			n.Version = "v1.0"
		}
		if strings.TrimSpace(n.Department) == "" {
			n.Department = "企业运营与治理中心"
		}
		if strings.TrimSpace(n.Author) == "" {
			n.Author = "规范编制组"
		}
		if strings.TrimSpace(n.Classification) == "" {
			n.Classification = "内部公开"
		}
		if strings.TrimSpace(n.HeaderText) == "" {
			n.HeaderText = fmt.Sprintf("%s | %s (%s)", n.DocCode, n.Title, n.Version)
		}
		if strings.TrimSpace(n.FooterText) == "" {
			n.FooterText = fmt.Sprintf("%s · %s", n.Department, n.Classification)
		}
		if len(n.Sections) == 0 {
			n.Sections = []PresetSectionSpec{
				{
					Heading:    "1. 目的与适用范围",
					Paragraphs: []string{"本规范明确业务执行标准、角色权责与留痕要求，适用于公司全部相关职能团队。"},
				},
				{
					Heading: "2. 职责与执行要求",
					Bullets: []string{
						"业务负责人确保流程按版本生效并定期复审。",
						"审批节点留存可追溯记录，严禁跳过合规闸口。",
					},
				},
			}
		}

	case PresetGovRedhead:
		n.AccentColor = sanitizeHexColor(n.AccentColor, "C8102E")
		if strings.TrimSpace(n.IssuingOrg) == "" {
			n.IssuingOrg = "企业集团总部文件"
		}
		if strings.TrimSpace(n.DocNumber) == "" {
			n.DocNumber = "企发〔2026〕1号"
		}
		if strings.TrimSpace(n.Signer) == "" {
			n.Signer = "总办签发"
		}
		if strings.TrimSpace(n.Title) == "" {
			n.Title = "关于印发年度数字化治理实施意见的通知"
		}
		if strings.TrimSpace(n.Addressee) == "" {
			n.Addressee = "各部门、各分子公司："
		}
		if strings.TrimSpace(n.StampOrg) == "" {
			n.StampOrg = strings.TrimSuffix(n.IssuingOrg, "文件")
		}
		if strings.TrimSpace(n.FooterText) == "" {
			n.FooterText = fmt.Sprintf("%s印发", n.StampOrg)
		}
		if len(n.Sections) == 0 {
			n.Sections = []PresetSectionSpec{
				{
					Heading:    "一、总体要求",
					Paragraphs: []string{"坚持合规先行、数据驱动与安全可控原则，统筹推进各业务线协同升级。"},
				},
				{
					Heading:    "二、重点工作任务",
					Paragraphs: []string{"各单位须对照年度目标分解责任清单，按季度报送阶段性进展。"},
				},
			}
		}

	case PresetBidProposal:
		n.AccentColor = sanitizeHexColor(n.AccentColor, "0F4C81")
		if strings.TrimSpace(n.ProjectName) == "" {
			if strings.TrimSpace(n.Title) != "" {
				n.ProjectName = n.Title
			} else {
				n.ProjectName = "政企智能知识与办公底座建设项目"
			}
		}
		if strings.TrimSpace(n.Title) == "" {
			n.Title = n.ProjectName + " — 投标文件"
		}
		if strings.TrimSpace(n.TenderCode) == "" {
			n.TenderCode = "ZB-2026-001"
		}
		if strings.TrimSpace(n.BidderName) == "" {
			n.BidderName = "投标单位全称（盖章）"
		}
		if strings.TrimSpace(n.LegalRep) == "" {
			n.LegalRep = "法定代表人（签字）"
		}
		if strings.TrimSpace(n.ValidityDays) == "" {
			n.ValidityDays = "90日历天"
		}
		if strings.TrimSpace(n.Currency) == "" {
			n.Currency = "CNY"
		}
		if strings.TrimSpace(n.HeaderText) == "" {
			n.HeaderText = fmt.Sprintf("%s | 招标编号：%s", n.ProjectName, n.TenderCode)
		}
		if strings.TrimSpace(n.FooterText) == "" {
			n.FooterText = fmt.Sprintf("投标人：%s", n.BidderName)
		}
		if len(n.Qualifications) == 0 {
			n.Qualifications = []string{
				"营业执照副本与独立法人资格声明",
				"ISO/IEC 27001 信息安全管理体系认证证书",
				"近三年同类政企项目实施业绩与验收证明",
			}
		}
		if len(n.PricingItems) == 0 {
			n.PricingItems = []PresetPricingItem{
				{Item: "核心平台软件授权", Spec: "企业标准版", Qty: "1 套", UnitPrice: "180,000.00", Subtotal: "180,000.00"},
				{Item: "私有化部署与实施服务", Spec: "含培训与验收", Qty: "1 项", UnitPrice: "60,000.00", Subtotal: "60,000.00"},
			}
		}
		if strings.TrimSpace(n.GrandTotal) == "" {
			n.GrandTotal = "240,000.00"
		}
		if len(n.Sections) == 0 {
			n.Sections = []PresetSectionSpec{
				{
					Heading:    "2.1 总体架构与安全合规设计",
					Paragraphs: []string{"采用私有化零信任隔离架构，满足数据不出域、权限最小化与全链路审计要求。"},
				},
			}
		}

	case PresetFinancialBrief:
		n.AccentColor = sanitizeHexColor(n.AccentColor, "0F766E")
		if strings.TrimSpace(n.Period) == "" {
			n.Period = "2026 Q4"
		}
		if strings.TrimSpace(n.CompanyName) == "" {
			n.CompanyName = "集团财务与经营分析部"
		}
		if strings.TrimSpace(n.Title) == "" {
			n.Title = fmt.Sprintf("%s 季度经营财报简报", n.Period)
		}
		if strings.TrimSpace(n.Author) == "" {
			n.Author = n.CompanyName
		}
		if strings.TrimSpace(n.HeaderText) == "" {
			n.HeaderText = fmt.Sprintf("%s | %s", n.CompanyName, n.Period)
		}
		if strings.TrimSpace(n.FooterText) == "" {
			n.FooterText = fmt.Sprintf("机密 · 仅供管理层审阅 | %s", n.Date)
		}
		if len(n.KPICards) == 0 {
			n.KPICards = []PresetKPICard{
				{Label: "营业收入", Value: "¥4,820万", Delta: "+18.4% YoY", Note: "超预算 4.2%"},
				{Label: "毛利率", Value: "64.8%", Delta: "+2.1pt", Note: "高毛利订阅占比提升"},
				{Label: "经营性现金流", Value: "¥1,160万", Delta: "+24.0% YoY", Note: "回款周期缩短至 38 天"},
			}
		}
		if n.FinancialTable == nil {
			n.FinancialTable = &PresetTableSpec{
				Caption: "分业务板块营收与毛利表现",
				Headers: []string{"业务板块", "本期营收(万元)", "同比增长", "毛利率"},
				Rows: [][]string{
					{"企业订阅软件", "3,120.0", "+26.5%", "78.2%"},
					{"私有化实施服务", "1,150.0", "+8.1%", "41.5%"},
					{"行业解决方案", "550.0", "+4.2%", "37.8%"},
				},
			}
		}
		if len(n.RiskAlerts) == 0 {
			n.RiskAlerts = []string{
				"个别大客户账期超过 90 天，需法务与财务协同跟进回款。",
				"下季度算力与云资源采购预算预计环比上升 9.5%，建议锁定阶梯折扣。",
			}
		}
	}

	return n
}

func sanitizePresetFilenameStem(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	for _, ext := range []string{".docx", ".typ", ".pdf"} {
		if strings.HasSuffix(strings.ToLower(s), ext) {
			s = s[:len(s)-len(ext)]
		}
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('-')
		}
	}
	clean := strings.Trim(b.String(), ".-_")
	if clean == "" {
		return fallback
	}
	return clean
}

// --- Typst Publication Master Generator ---

func buildPresetTypst(req RenderPresetDocRequest) (string, error) {
	paper := normalizeTypstPaper(req.PageSize)
	accent := sanitizeHexColor(req.AccentColor, "1D4ED8")
	fontFamily := sanitizeTypstFont(req.FontFamily)

	var b strings.Builder
	b.Grow(8192)
	fmt.Fprintf(&b, "// Generated deterministically by FDBase ext-office-tools corporate preset library (%s)\n", req.Preset)
	fmt.Fprintf(&b, "#set document(title: %s, author: %s)\n", quoteTypstString(req.Title), quoteTypstString(req.Author))

	// Page setup tailored per preset.
	b.WriteString("#set page(\n")
	fmt.Fprintf(&b, "  paper: %s,\n", quoteTypstString(paper))
	if req.Preset == PresetGovRedhead {
		// GB/T 9704 margins: top 3.7cm, bottom 3.5cm, left 2.8cm, right 2.6cm
		b.WriteString("  margin: (top: 3.7cm, bottom: 3.5cm, left: 2.8cm, right: 2.6cm),\n")
	} else {
		b.WriteString("  margin: (top: 2.3cm, bottom: 2.2cm, left: 2.1cm, right: 2.1cm),\n")
	}
	if strings.TrimSpace(req.HeaderText) != "" && req.Preset != PresetGovRedhead {
		fmt.Fprintf(&b, "  header: align(right, text(size: 8.5pt, fill: rgb(\"#64748B\"), %s)),\n", quoteTypstString(req.HeaderText))
	}
	if strings.TrimSpace(req.FooterText) != "" {
		fmt.Fprintf(&b, "  footer: grid(columns: (1fr, auto), align(left, text(size: 8.5pt, fill: rgb(\"#64748B\"), %s)), align(right, context text(size: 8.5pt, fill: rgb(\"#64748B\"), counter(page).display(\"— 1 —\")))),\n", quoteTypstString(req.FooterText))
	} else {
		b.WriteString("  footer: align(center, context text(size: 8.5pt, fill: rgb(\"#64748B\"), counter(page).display(\"— 1 —\"))),\n")
	}
	b.WriteString(")\n")

	if fontFamily != "" {
		fmt.Fprintf(&b, "#set text(font: (%s, \"Noto Serif CJK SC\", \"Noto Sans CJK SC\", \"PingFang SC\", \"Liberation Sans\"), size: 10.5pt, fill: rgb(\"#111827\"))\n", quoteTypstString(fontFamily))
	} else if req.Preset == PresetGovRedhead {
		b.WriteString("#set text(font: (\"FangSong\", \"Noto Serif CJK SC\", \"Songti SC\", \"PingFang SC\", \"Liberation Serif\"), size: 12pt, fill: rgb(\"#111827\"))\n")
	} else {
		b.WriteString("#set text(font: (\"Noto Sans CJK SC\", \"PingFang SC\", \"Microsoft YaHei\", \"Liberation Sans\"), size: 10.5pt, fill: rgb(\"#111827\"))\n")
	}
	b.WriteString("#set par(leading: 0.8em, justify: true)\n\n")

	switch req.Preset {
	case PresetCorpStandard:
		writeTypstCorpStandard(&b, req, accent)
	case PresetGovRedhead:
		writeTypstGovRedhead(&b, req, accent)
	case PresetBidProposal:
		writeTypstBidProposal(&b, req, accent)
	case PresetFinancialBrief:
		writeTypstFinancialBrief(&b, req, accent)
	}

	return b.String(), nil
}

func writeTypstCorpStandard(b *strings.Builder, req RenderPresetDocRequest, accent string) {
	fmt.Fprintf(b, "#block(width: 100%%, inset: (bottom: 10pt), stroke: (bottom: 2pt + rgb(\"#%s\")))[\n", accent)
	fmt.Fprintf(b, "  #text(size: 9pt, weight: \"bold\", fill: rgb(\"#%s\"), %s)\n", accent, quoteTypstString(req.DocCode+" · "+req.Classification))
	fmt.Fprintf(b, "  #v(4pt)\n  #text(size: 20pt, weight: \"bold\", fill: rgb(\"#0F172A\"), %s)\n", quoteTypstString(req.Title))
	if strings.TrimSpace(req.Subtitle) != "" {
		fmt.Fprintf(b, "  #v(4pt)\n  #text(size: 11pt, fill: rgb(\"#475569\"), %s)\n", quoteTypstString(req.Subtitle))
	}
	b.WriteString("]\n#v(8pt)\n")

	// Document control metadata grid
	writePresetTypstTable(b, &PresetTableSpec{
		Headers: []string{"文档编号", "版本号", "归属部门", "编制人", "生效日期"},
		Rows: [][]string{
			{req.DocCode, req.Version, req.Department, req.Author, req.Date},
		},
	}, accent)

	if strings.TrimSpace(req.Summary) != "" {
		writePresetTypstCallout(b, "文档摘要", req.Summary, accent)
	}
	writePresetTypstSections(b, req.Sections, accent)
	if strings.TrimSpace(req.Callout) != "" {
		writePresetTypstCallout(b, "合规提示", req.Callout, "D97706")
	}
}

func writeTypstGovRedhead(b *strings.Builder, req RenderPresetDocRequest, accent string) {
	// Optional secrecy & urgency top-left lines (GB/T 9704)
	if strings.TrimSpace(req.Secrecy) != "" {
		fmt.Fprintf(b, "#text(size: 10.5pt, weight: \"bold\", %s)\n#v(2pt)\n", quoteTypstString("密级："+req.Secrecy))
	}
	if strings.TrimSpace(req.Urgency) != "" {
		fmt.Fprintf(b, "#text(size: 10.5pt, weight: \"bold\", %s)\n#v(2pt)\n", quoteTypstString("紧急程度："+req.Urgency))
	}

	// Iconic red masthead
	fmt.Fprintf(b, "#align(center, text(size: 26pt, weight: \"bold\", fill: rgb(\"#%s\"), tracking: 0.12em, %s))\n", accent, quoteTypstString(req.IssuingOrg))
	b.WriteString("#v(12pt)\n")

	// Document number + Signer row
	b.WriteString("#grid(\n  columns: (1fr, auto),\n")
	fmt.Fprintf(b, "  align(left, text(size: 11pt, %s)),\n", quoteTypstString(req.DocNumber))
	fmt.Fprintf(b, "  align(right, text(size: 11pt, %s)),\n", quoteTypstString("签发人："+req.Signer))
	b.WriteString(")\n#v(4pt)\n")

	// Iconic GB/T 9704 double red horizontal separator rule
	fmt.Fprintf(b, "#line(length: 100%%, stroke: 2.2pt + rgb(\"#%s\"))\n", accent)
	b.WriteString("#v(-7pt)\n")
	fmt.Fprintf(b, "#line(length: 100%%, stroke: 0.7pt + rgb(\"#%s\"))\n", accent)
	b.WriteString("#v(16pt)\n")

	// Centered formal title
	fmt.Fprintf(b, "#align(center, text(size: 18pt, weight: \"bold\", fill: rgb(\"#0F172A\"), %s))\n#v(14pt)\n", quoteTypstString(req.Title))

	// Addressee
	fmt.Fprintf(b, "#par(first-line-indent: 0em)[%s]\n#v(6pt)\n", escapeTypstContent(req.Addressee))

	if strings.TrimSpace(req.Summary) != "" {
		fmt.Fprintf(b, "#par(first-line-indent: 2em)[%s]\n#v(6pt)\n", escapeTypstContent(req.Summary))
	}

	for _, sec := range req.Sections {
		if strings.TrimSpace(sec.Heading) != "" {
			fmt.Fprintf(b, "#v(6pt)\n#text(size: 13pt, weight: \"bold\", %s)\n#v(4pt)\n", quoteTypstString(sec.Heading))
		}
		for _, p := range sec.Paragraphs {
			fmt.Fprintf(b, "#par(first-line-indent: 2em)[%s]\n", escapeTypstContent(p))
		}
		for _, item := range sec.Bullets {
			fmt.Fprintf(b, "- %s\n", escapeTypstContent(item))
		}
		if sec.Table != nil {
			writePresetTypstTable(b, sec.Table, accent)
		}
	}

	if len(req.Attachments) > 0 {
		b.WriteString("#v(10pt)\n#text(weight: \"bold\", \"附件：\")\n")
		for i, att := range req.Attachments {
			fmt.Fprintf(b, "#par(first-line-indent: 2em)[%d. %s]\n", i+1, escapeTypstContent(att))
		}
	}

	// Right-aligned stamp organization and formal issue date
	b.WriteString("#v(24pt)\n")
	fmt.Fprintf(b, "#align(right, text(size: 12pt, weight: \"bold\", %s))\n", quoteTypstString(req.StampOrg))
	fmt.Fprintf(b, "#align(right, text(size: 11pt, %s))\n", quoteTypstString(req.Date))

	// Bottom CC block (抄送)
	if len(req.CCOrgs) > 0 {
		b.WriteString("#v(18pt)\n#line(length: 100%, stroke: 0.75pt + rgb(\"#334155\"))\n")
		fmt.Fprintf(b, "#text(size: 9.5pt, %s)\n", quoteTypstString("抄送："+strings.Join(req.CCOrgs, "，")+"。"))
		b.WriteString("#line(length: 100%, stroke: 0.75pt + rgb(\"#334155\"))\n")
	}
}

func writeTypstBidProposal(b *strings.Builder, req RenderPresetDocRequest, accent string) {
	// Formal Cover Page
	b.WriteString("#v(2.5cm)\n")
	fmt.Fprintf(b, "#align(center, text(size: 11pt, weight: \"bold\", fill: rgb(\"#%s\"), %s))\n", accent, quoteTypstString("招标编号："+req.TenderCode))
	b.WriteString("#v(16pt)\n")
	fmt.Fprintf(b, "#align(center, text(size: 24pt, weight: \"bold\", fill: rgb(\"#0F172A\"), %s))\n", quoteTypstString(req.ProjectName))
	b.WriteString("#v(10pt)\n")
	fmt.Fprintf(b, "#align(center, text(size: 16pt, weight: \"bold\", fill: rgb(\"#%s\"), \"投 标 文 件\"))\n", accent)
	b.WriteString("#v(2cm)\n")
	writePresetTypstTable(b, &PresetTableSpec{
		Headers: []string{"项目信息", "投标响应内容"},
		Rows: [][]string{
			{"投标人全称", req.BidderName},
			{"法定代表人", req.LegalRep},
			{"投标有效期", req.ValidityDays},
			{"投标报价总额 (" + req.Currency + ")", req.GrandTotal},
			{"提交日期", req.Date},
		},
	}, accent)
	b.WriteString("#pagebreak()\n\n")

	// Chapter 1: Qualifications
	fmt.Fprintf(b, "#text(size: 15pt, weight: \"bold\", fill: rgb(\"#%s\"), \"第一章 资格审查与企业资质证明\")\n#v(6pt)\n", accent)
	for _, q := range req.Qualifications {
		fmt.Fprintf(b, "- %s\n", escapeTypstContent(q))
	}
	b.WriteString("#v(10pt)\n")

	// Chapter 2: Technical Proposal
	fmt.Fprintf(b, "#text(size: 15pt, weight: \"bold\", fill: rgb(\"#%s\"), \"第二章 技术实施方案\")\n#v(6pt)\n", accent)
	if strings.TrimSpace(req.Summary) != "" {
		writePresetTypstCallout(b, "方案总述", req.Summary, accent)
	}
	writePresetTypstSections(b, req.Sections, accent)

	// Chapter 3: Commercial Pricing
	fmt.Fprintf(b, "#v(10pt)\n#text(size: 15pt, weight: \"bold\", fill: rgb(\"#%s\"), \"第三章 商务报价清单\")\n#v(6pt)\n", accent)
	rows := make([][]string, 0, len(req.PricingItems)+1)
	for _, item := range req.PricingItems {
		rows = append(rows, []string{item.Item, item.Spec, item.Qty, item.UnitPrice, item.Subtotal})
	}
	rows = append(rows, []string{"合计总价 (" + req.Currency + ")", "", "", "", req.GrandTotal})
	writePresetTypstTable(b, &PresetTableSpec{
		Caption: "分项报价明细表（货币单位：" + req.Currency + "）",
		Headers: []string{"报价项目", "规格/说明", "数量", "单价", "小计"},
		Rows:    rows,
	}, accent)
	if strings.TrimSpace(req.DeliveryTerms) != "" {
		fmt.Fprintf(b, "#par[%s]\n", escapeTypstContent("交付周期与条款："+req.DeliveryTerms))
	}
	if strings.TrimSpace(req.Warranty) != "" {
		fmt.Fprintf(b, "#par[%s]\n", escapeTypstContent("质保与运维承诺："+req.Warranty))
	}
}

func writeTypstFinancialBrief(b *strings.Builder, req RenderPresetDocRequest, accent string) {
	fmt.Fprintf(b, "#block(width: 100%%, fill: rgb(\"#F8FAFC\"), inset: 14pt, radius: 4pt, stroke: (left: 4pt + rgb(\"#%s\")))[\n", accent)
	fmt.Fprintf(b, "  #text(size: 9pt, weight: \"bold\", fill: rgb(\"#%s\"), %s)\n", accent, quoteTypstString(req.CompanyName+" · "+req.Period))
	fmt.Fprintf(b, "  #v(4pt)\n  #text(size: 19pt, weight: \"bold\", fill: rgb(\"#0F172A\"), %s)\n", quoteTypstString(req.Title))
	fmt.Fprintf(b, "  #v(2pt)\n  #text(size: 9pt, fill: rgb(\"#64748B\"), %s)\n", quoteTypstString("报告日期："+req.Date+" | 编制："+req.Author))
	b.WriteString("]\n#v(12pt)\n")

	// KPI strip grid
	if len(req.KPICards) > 0 {
		cols := make([]string, len(req.KPICards))
		for i := range cols {
			cols[i] = "1fr"
		}
		fmt.Fprintf(b, "#grid(\n  columns: (%s),\n  gutter: 8pt,\n", strings.Join(cols, ", "))
		for _, kpi := range req.KPICards {
			fmt.Fprintf(b, "  box(width: 100%%, inset: 10pt, radius: 4pt, stroke: 0.75pt + rgb(\"#CBD5E1\"), fill: rgb(\"#FFFFFF\"))[\n")
			fmt.Fprintf(b, "    #text(size: 8.5pt, fill: rgb(\"#64748B\"), %s)\n    #v(3pt)\n", quoteTypstString(kpi.Label))
			fmt.Fprintf(b, "    #text(size: 15pt, weight: \"bold\", fill: rgb(\"#%s\"), %s)\n", accent, quoteTypstString(kpi.Value))
			if strings.TrimSpace(kpi.Delta) != "" {
				fmt.Fprintf(b, "    #v(2pt)\n    #text(size: 8.5pt, weight: \"semibold\", fill: rgb(\"#0F172A\"), %s)\n", quoteTypstString(kpi.Delta))
			}
			if strings.TrimSpace(kpi.Note) != "" {
				fmt.Fprintf(b, "    #v(2pt)\n    #text(size: 8pt, fill: rgb(\"#64748B\"), %s)\n", quoteTypstString(kpi.Note))
			}
			b.WriteString("  ],\n")
		}
		b.WriteString(")\n#v(12pt)\n")
	}

	if strings.TrimSpace(req.Summary) != "" {
		writePresetTypstCallout(b, "管理层经营摘要", req.Summary, accent)
	}
	if req.FinancialTable != nil {
		writePresetTypstTable(b, req.FinancialTable, accent)
	}
	writePresetTypstSections(b, req.Sections, accent)

	if len(req.RiskAlerts) > 0 {
		writePresetTypstCallout(b, "风险预警与关注事项", strings.Join(req.RiskAlerts, "\n"), "DC2626")
	}
	if strings.TrimSpace(req.Outlook) != "" {
		writePresetTypstCallout(b, "下季度经营展望", req.Outlook, accent)
	}
}

func writePresetTypstSections(b *strings.Builder, sections []PresetSectionSpec, accent string) {
	for _, sec := range sections {
		if strings.TrimSpace(sec.Heading) != "" {
			fmt.Fprintf(b, "#v(8pt)\n#text(size: 13pt, weight: \"bold\", fill: rgb(\"#%s\"), %s)\n#v(4pt)\n", accent, quoteTypstString(sec.Heading))
		}
		for _, p := range sec.Paragraphs {
			fmt.Fprintf(b, "#par[%s]\n", escapeTypstContent(p))
		}
		for _, item := range sec.Bullets {
			fmt.Fprintf(b, "- %s\n", escapeTypstContent(item))
		}
		if sec.Table != nil {
			writePresetTypstTable(b, sec.Table, accent)
		}
		if strings.TrimSpace(sec.Callout) != "" {
			writePresetTypstCallout(b, "重点说明", sec.Callout, accent)
		}
	}
}

func writePresetTypstCallout(b *strings.Builder, title, body, accent string) {
	fmt.Fprintf(b, "#block(width: 100%%, fill: rgb(\"#F8FAFC\"), inset: 10pt, radius: 3pt, stroke: (left: 3pt + rgb(\"#%s\")))[\n", accent)
	fmt.Fprintf(b, "  #text(size: 9.5pt, weight: \"bold\", fill: rgb(\"#%s\"), %s)\n  #v(3pt)\n", accent, quoteTypstString(title))
	fmt.Fprintf(b, "  %s\n", escapeTypstContent(body))
	b.WriteString("]\n#v(8pt)\n")
}

func writePresetTypstTable(b *strings.Builder, tbl *PresetTableSpec, accent string) {
	if tbl == nil || len(tbl.Headers) == 0 {
		return
	}
	if strings.TrimSpace(tbl.Caption) != "" {
		fmt.Fprintf(b, "#text(size: 9.5pt, weight: \"bold\", fill: rgb(\"#334155\"), %s)\n#v(3pt)\n", quoteTypstString(tbl.Caption))
	}
	cols := len(tbl.Headers)
	fmt.Fprintf(b, "#table(\n  columns: %d,\n  inset: 6pt,\n  stroke: 0.5pt + rgb(\"#CBD5E1\"),\n  fill: (_, row) => if row == 0 { rgb(\"#F1F5F9\") } else { none },\n", cols)
	for _, h := range tbl.Headers {
		fmt.Fprintf(b, "  [#text(weight: \"bold\", fill: rgb(\"#%s\"), %s)],\n", accent, quoteTypstString(h))
	}
	for _, r := range tbl.Rows {
		for c := 0; c < cols; c++ {
			val := ""
			if c < len(r) {
				val = r[c]
			}
			fmt.Fprintf(b, "  [%s],\n", escapeTypstContent(val))
		}
	}
	b.WriteString(")\n#v(8pt)\n")
}

// --- Pure Go OOXML (.docx) Corporate Master Generator ---

func buildPresetDocx(req RenderPresetDocRequest) ([]byte, error) {
	accent := sanitizeHexColor(req.AccentColor, "1D4ED8")

	var body strings.Builder
	body.Grow(8192)

	switch req.Preset {
	case PresetCorpStandard:
		writeDocxPara(&body, req.DocCode+" · "+req.Classification, accent, 18, true, "left", false)
		writeDocxStyledPara(&body, "Title", req.Title)
		if strings.TrimSpace(req.Subtitle) != "" {
			writeDocxPara(&body, req.Subtitle, "475569", 22, false, "left", false)
		}
		writeDocxTable(&body, []string{"文档编号", "版本号", "归属部门", "编制人", "生效日期"},
			[][]string{{req.DocCode, req.Version, req.Department, req.Author, req.Date}}, accent)
		if strings.TrimSpace(req.Summary) != "" {
			writeDocxCallout(&body, "文档摘要", req.Summary, accent)
		}
		writeDocxSections(&body, req.Sections, accent)
		if strings.TrimSpace(req.Callout) != "" {
			writeDocxCallout(&body, "合规提示", req.Callout, "D97706")
		}

	case PresetGovRedhead:
		if strings.TrimSpace(req.Secrecy) != "" {
			writeDocxPara(&body, "密级："+req.Secrecy, "111827", 21, true, "left", false)
		}
		if strings.TrimSpace(req.Urgency) != "" {
			writeDocxPara(&body, "紧急程度："+req.Urgency, "111827", 21, true, "left", false)
		}
		// Centered red masthead (红头)
		writeDocxPara(&body, req.IssuingOrg, accent, 48, true, "center", false)
		// Doc number + Signer + Iconic double red bottom border
		writeDocxRedLineHeader(&body, req.DocNumber, "签发人："+req.Signer, accent)
		// Centered notice title
		writeDocxPara(&body, req.Title, "0F172A", 36, true, "center", false)
		writeDocxPara(&body, req.Addressee, "111827", 24, false, "left", false)
		if strings.TrimSpace(req.Summary) != "" {
			writeDocxPara(&body, req.Summary, "111827", 24, false, "left", true)
		}
		for _, sec := range req.Sections {
			if strings.TrimSpace(sec.Heading) != "" {
				writeDocxStyledPara(&body, "Heading1", sec.Heading)
			}
			for _, p := range sec.Paragraphs {
				writeDocxPara(&body, p, "111827", 24, false, "left", true)
			}
			for _, bItem := range sec.Bullets {
				writeDocxPara(&body, "• "+bItem, "111827", 22, false, "left", false)
			}
			if sec.Table != nil {
				writeDocxTable(&body, sec.Table.Headers, sec.Table.Rows, accent)
			}
		}
		if len(req.Attachments) > 0 {
			writeDocxPara(&body, "附件：", "111827", 24, true, "left", false)
			for i, att := range req.Attachments {
				writeDocxPara(&body, fmt.Sprintf("%d. %s", i+1, att), "111827", 24, false, "left", true)
			}
		}
		writeDocxPara(&body, req.StampOrg, "111827", 24, true, "right", false)
		writeDocxPara(&body, req.Date, "111827", 22, false, "right", false)
		if len(req.CCOrgs) > 0 {
			writeDocxCallout(&body, "抄送", strings.Join(req.CCOrgs, "，")+"。", "334155")
		}

	case PresetBidProposal:
		writeDocxPara(&body, "招标编号："+req.TenderCode, accent, 22, true, "center", false)
		writeDocxPara(&body, req.ProjectName, "0F172A", 44, true, "center", false)
		writeDocxPara(&body, "投 标 文 件", accent, 34, true, "center", false)
		writeDocxTable(&body, []string{"项目信息", "投标响应内容"}, [][]string{
			{"投标人全称", req.BidderName},
			{"法定代表人", req.LegalRep},
			{"投标有效期", req.ValidityDays},
			{"投标报价总额 (" + req.Currency + ")", req.GrandTotal},
			{"提交日期", req.Date},
		}, accent)
		// Page break after cover
		body.WriteString(`<w:p><w:r><w:br w:type="page"/></w:r></w:p>`)
		writeDocxStyledPara(&body, "Heading1", "第一章 资格审查与企业资质证明")
		for _, q := range req.Qualifications {
			writeDocxPara(&body, "• "+q, "111827", 21, false, "left", false)
		}
		writeDocxStyledPara(&body, "Heading1", "第二章 技术实施方案")
		if strings.TrimSpace(req.Summary) != "" {
			writeDocxCallout(&body, "方案总述", req.Summary, accent)
		}
		writeDocxSections(&body, req.Sections, accent)
		writeDocxStyledPara(&body, "Heading1", "第三章 商务报价清单")
		rows := make([][]string, 0, len(req.PricingItems)+1)
		for _, it := range req.PricingItems {
			rows = append(rows, []string{it.Item, it.Spec, it.Qty, it.UnitPrice, it.Subtotal})
		}
		rows = append(rows, []string{"合计总价 (" + req.Currency + ")", "", "", "", req.GrandTotal})
		writeDocxTable(&body, []string{"报价项目", "规格/说明", "数量", "单价", "小计"}, rows, accent)
		if strings.TrimSpace(req.DeliveryTerms) != "" {
			writeDocxPara(&body, "交付周期与条款："+req.DeliveryTerms, "111827", 21, false, "left", false)
		}
		if strings.TrimSpace(req.Warranty) != "" {
			writeDocxPara(&body, "质保与运维承诺："+req.Warranty, "111827", 21, false, "left", false)
		}

	case PresetFinancialBrief:
		writeDocxPara(&body, req.CompanyName+" · "+req.Period, accent, 20, true, "left", false)
		writeDocxStyledPara(&body, "Title", req.Title)
		writeDocxPara(&body, "报告日期："+req.Date+" | 编制："+req.Author, "64748B", 18, false, "left", false)
		if len(req.KPICards) > 0 {
			kpiRows := make([][]string, 0, len(req.KPICards))
			for _, k := range req.KPICards {
				kpiRows = append(kpiRows, []string{k.Label, k.Value, k.Delta, k.Note})
			}
			writeDocxTable(&body, []string{"核心指标", "本期表现", "同比/环比", "备注"}, kpiRows, accent)
		}
		if strings.TrimSpace(req.Summary) != "" {
			writeDocxCallout(&body, "管理层经营摘要", req.Summary, accent)
		}
		if req.FinancialTable != nil {
			if strings.TrimSpace(req.FinancialTable.Caption) != "" {
				writeDocxStyledPara(&body, "Heading2", req.FinancialTable.Caption)
			}
			writeDocxTable(&body, req.FinancialTable.Headers, req.FinancialTable.Rows, accent)
		}
		writeDocxSections(&body, req.Sections, accent)
		if len(req.RiskAlerts) > 0 {
			writeDocxCallout(&body, "风险预警与关注事项", strings.Join(req.RiskAlerts, "；"), "DC2626")
		}
		if strings.TrimSpace(req.Outlook) != "" {
			writeDocxCallout(&body, "下季度经营展望", req.Outlook, accent)
		}
	}

	documentXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n" +
		`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
		`<w:body>` + body.String() +
		`<w:sectPr><w:headerReference w:type="default" r:id="rId1"/><w:footerReference w:type="default" r:id="rId2"/><w:pgSz w:w="11906" w:h="16838"/><w:pgMar w:top="1440" w:right="1260" w:bottom="1440" w:left="1260" w:header="720" w:footer="720"/></w:sectPr>` +
		`</w:body></w:document>`

	headerXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:hdr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:p><w:pPr><w:jc w:val="right"/></w:pPr><w:r><w:rPr><w:color w:val="64748B"/><w:sz w:val="18"/></w:rPr><w:t>%s</w:t></w:r></w:p>
</w:hdr>`, EscapeXMLText(req.HeaderText))

	footerXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:ftr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:p><w:pPr><w:jc w:val="center"/></w:pPr><w:r><w:rPr><w:color w:val="64748B"/><w:sz w:val="18"/></w:rPr><w:t>%s</w:t></w:r></w:p>
</w:ftr>`, EscapeXMLText(req.FooterText))

	stylesXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:style w:type="paragraph" w:default="1" w:styleId="Normal">
    <w:name w:val="Normal"/>
    <w:rPr><w:rFonts w:ascii="Noto Sans CJK SC" w:eastAsia="Noto Sans CJK SC" w:hAnsi="Noto Sans CJK SC"/><w:sz w:val="21"/></w:rPr>
  </w:style>
  <w:style w:type="paragraph" w:styleId="Title">
    <w:name w:val="Title"/>
    <w:pPr><w:spacing w:before="120" w:after="160"/></w:pPr>
    <w:rPr><w:b/><w:color w:val="0F172A"/><w:sz w:val="40"/></w:rPr>
  </w:style>
  <w:style w:type="paragraph" w:styleId="Heading1">
    <w:name w:val="heading 1"/>
    <w:pPr><w:spacing w:before="240" w:after="120"/></w:pPr>
    <w:rPr><w:b/><w:color w:val="%s"/><w:sz w:val="30"/></w:rPr>
  </w:style>
  <w:style w:type="paragraph" w:styleId="Heading2">
    <w:name w:val="heading 2"/>
    <w:pPr><w:spacing w:before="180" w:after="80"/></w:pPr>
    <w:rPr><w:b/><w:color w:val="1F2937"/><w:sz w:val="26"/></w:rPr>
  </w:style>
</w:styles>`, accent)

	contentTypesXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
  <Override PartName="/word/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.styles+xml"/>
  <Override PartName="/word/header1.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.header+xml"/>
  <Override PartName="/word/footer1.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.footer+xml"/>
</Types>`

	rootRelsXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>
</Relationships>`

	docRelsXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/header" Target="header1.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/footer" Target="footer1.xml"/>
  <Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>
</Relationships>`

	parts := map[string]string{
		"[Content_Types].xml":          contentTypesXML,
		"_rels/.rels":                  rootRelsXML,
		"word/_rels/document.xml.rels": docRelsXML,
		"word/styles.xml":              stylesXML,
		"word/header1.xml":             headerXML,
		"word/footer1.xml":             footerXML,
		"word/document.xml":            documentXML,
	}

	keys := make([]string, 0, len(parts))
	for k := range parts {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range keys {
		data := []byte(parts[name])
		if err := ValidateXMLWellFormed(data); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("preset docx part %s invalid xml: %w", name, err)
		}
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("create preset docx part %s: %w", name, err)
		}
		if _, err := w.Write(data); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("write preset docx part %s: %w", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("finalize preset docx zip: %w", err)
	}
	if buf.Len() == 0 {
		return nil, errors.New("generated empty preset docx")
	}
	return buf.Bytes(), nil
}

func writeDocxStyledPara(b *strings.Builder, styleID, text string) {
	fmt.Fprintf(b, `<w:p><w:pPr><w:pStyle w:val="%s"/></w:pPr><w:r><w:t xml:space="preserve">%s</w:t></w:r></w:p>`,
		EscapeXMLAttr(styleID), EscapeXMLText(text))
}

func writeDocxPara(b *strings.Builder, text, colorHex string, halfPt int, bold bool, align string, firstLineIndent bool) {
	b.WriteString(`<w:p><w:pPr>`)
	if align != "" && align != "left" {
		fmt.Fprintf(b, `<w:jc w:val="%s"/>`, EscapeXMLAttr(align))
	}
	if firstLineIndent {
		b.WriteString(`<w:ind w:firstLine="480"/>`)
	}
	b.WriteString(`<w:spacing w:after="100"/></w:pPr><w:r><w:rPr>`)
	if bold {
		b.WriteString(`<w:b/>`)
	}
	if colorHex != "" {
		fmt.Fprintf(b, `<w:color w:val="%s"/>`, EscapeXMLAttr(colorHex))
	}
	if halfPt > 0 {
		fmt.Fprintf(b, `<w:sz w:val="%d"/><w:szCs w:val="%d"/>`, halfPt, halfPt)
	}
	fmt.Fprintf(b, `</w:rPr><w:t xml:space="preserve">%s</w:t></w:r></w:p>`, EscapeXMLText(text))
}

func writeDocxRedLineHeader(b *strings.Builder, docNumber, signer, accent string) {
	fmt.Fprintf(b,
		`<w:p><w:pPr><w:pBdr><w:bottom w:val="thickThinSmallGap" w:sz="18" w:space="6" w:color="%s"/></w:pBdr><w:spacing w:after="200"/></w:pPr>`+
			`<w:r><w:rPr><w:sz w:val="22"/></w:rPr><w:t xml:space="preserve">%s    %s</w:t></w:r></w:p>`,
		EscapeXMLAttr(accent), EscapeXMLText(docNumber), EscapeXMLText(signer))
}

func writeDocxCallout(b *strings.Builder, title, body, accent string) {
	fmt.Fprintf(b,
		`<w:p><w:pPr><w:pBdr><w:left w:val="single" w:sz="24" w:space="8" w:color="%s"/></w:pBdr><w:shd w:val="clear" w:color="auto" w:fill="F8FAFC"/><w:spacing w:before="100" w:after="140"/></w:pPr>`+
			`<w:r><w:rPr><w:b/><w:color w:val="%s"/><w:sz w:val="20"/></w:rPr><w:t xml:space="preserve">%s: </w:t></w:r>`+
			`<w:r><w:rPr><w:sz w:val="20"/></w:rPr><w:t xml:space="preserve">%s</w:t></w:r></w:p>`,
		EscapeXMLAttr(accent), EscapeXMLAttr(accent), EscapeXMLText(title), EscapeXMLText(body))
}

func writeDocxSections(b *strings.Builder, sections []PresetSectionSpec, accent string) {
	for _, sec := range sections {
		if strings.TrimSpace(sec.Heading) != "" {
			writeDocxStyledPara(b, "Heading1", sec.Heading)
		}
		for _, p := range sec.Paragraphs {
			writeDocxPara(b, p, "111827", 21, false, "left", false)
		}
		for _, item := range sec.Bullets {
			writeDocxPara(b, "• "+item, "111827", 21, false, "left", false)
		}
		if sec.Table != nil {
			if strings.TrimSpace(sec.Table.Caption) != "" {
				writeDocxPara(b, sec.Table.Caption, "334155", 19, true, "left", false)
			}
			writeDocxTable(b, sec.Table.Headers, sec.Table.Rows, accent)
		}
		if strings.TrimSpace(sec.Callout) != "" {
			writeDocxCallout(b, "重点说明", sec.Callout, accent)
		}
	}
}

func writeDocxTable(b *strings.Builder, headers []string, rows [][]string, accent string) {
	if len(headers) == 0 {
		return
	}
	b.WriteString(`<w:tbl><w:tblPr><w:tblW w:w="9360" w:type="dxa"/><w:tblBorders>` +
		`<w:top w:val="single" w:sz="4" w:space="0" w:color="CBD5E1"/>` +
		`<w:left w:val="single" w:sz="4" w:space="0" w:color="CBD5E1"/>` +
		`<w:bottom w:val="single" w:sz="4" w:space="0" w:color="CBD5E1"/>` +
		`<w:right w:val="single" w:sz="4" w:space="0" w:color="CBD5E1"/>` +
		`<w:insideH w:val="single" w:sz="4" w:space="0" w:color="CBD5E1"/>` +
		`<w:insideV w:val="single" w:sz="4" w:space="0" w:color="CBD5E1"/>` +
		`</w:tblBorders></w:tblPr>`)
	// Header row
	b.WriteString(`<w:tr>`)
	for _, h := range headers {
		fmt.Fprintf(b, `<w:tc><w:tcPr><w:shd w:val="clear" w:color="auto" w:fill="F1F5F9"/></w:tcPr><w:p><w:r><w:rPr><w:b/><w:color w:val="%s"/><w:sz w:val="20"/></w:rPr><w:t xml:space="preserve">%s</w:t></w:r></w:p></w:tc>`,
			EscapeXMLAttr(accent), EscapeXMLText(h))
	}
	b.WriteString(`</w:tr>`)
	// Data rows
	for _, r := range rows {
		b.WriteString(`<w:tr>`)
		for i := range headers {
			val := ""
			if i < len(r) {
				val = r[i]
			}
			fmt.Fprintf(b, `<w:tc><w:p><w:r><w:rPr><w:sz w:val="20"/></w:rPr><w:t xml:space="preserve">%s</w:t></w:r></w:p></w:tc>`, EscapeXMLText(val))
		}
		b.WriteString(`</w:tr>`)
	}
	b.WriteString(`</w:tbl>`)
}
