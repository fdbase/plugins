package main

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ParsedOrder holds deterministic extraction output from raw unstructured text.
type ParsedOrder struct {
	CustomerName      string
	ContactName       string
	ContactPhone      string
	ContactEmail      string
	Currency          string
	DeliveryDate      string
	Items             []LineItem
	StatedTotalCents  int64
	TotalCents        int64
	FieldEvidence     map[string]FieldEvidence
	OverallConfidence float64
}

var (
	reEmailAddr     = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reCNMobile      = regexp.MustCompile(`(?:\+?86[\-\s]?)?1[3-9]\d[\-\s]?\d{4}[\-\s]?\d{4}`)
	reIntlPhone     = regexp.MustCompile(`(?:\+\d{1,3}[\-\s]?)?(?:\(?\d{2,4}\)?[\-\s]?)\d{3,4}[\-\s]?\d{3,5}`)
	rePhoneLabel    = regexp.MustCompile(`(?i)(?:电话|手机|联系电话|手机号|Tel|Phone|Mobile|联系方式)\s*[:：是为]?\s*([+\d][\d\-\s()]{6,22}\d)`)
	reEmailFrom     = regexp.MustCompile(`(?im)^(?:From|发件人)\s*[:：]\s*(.+)$`)
	reCustomerKV    = regexp.MustCompile(`(?im)^(?:客户名称|客户|购货单位|买方|采购方|收货单位|公司名称|公司|Buyer|Customer|Company|Client|Bill\s*To)\s*[:：]\s*(.+)$`)
	reContactKV     = regexp.MustCompile(`(?im)^(?:联系人|收货人|对接人|Contact|Attn)\s*[:：]\s*(.+)$`)
	reDeliveryKV    = regexp.MustCompile(`(?im)^(?:交期|交货日期|交货时间|发货日期|交付日期|到货日期|Delivery\s*Date|Delivery|Ship\s*By|Due\s*Date)\s*[:：]\s*(.+)$`)
	reTotalLine     = regexp.MustCompile(`(?i)(?:合计金额|总金额|总计|合计|总额|总价|总共|一共|Grand\s*Total|Order\s*Total|Total\s*Amount|Total)\s*(?:\([^)]*\))?\s*(?:[:：是为约]|大概|大约|差不多)?\s*(?:RMB|CNY|USD|EUR|GBP|HKD|JPY|US\$|HK\$|JP¥|￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?)\s*(万|千|[kK])?\s*(?:元|块|人民币|美元|美金|欧元|英镑|港币|日元|CNY|RMB|USD|EUR|GBP|HKD|JPY)?`)
	reISODate       = regexp.MustCompile(`\b(20\d{2})[-/.](\d{1,2})[-/.](\d{1,2})\b`)
	reCNFullDate    = regexp.MustCompile(`(20\d{2})\s*年\s*(\d{1,2})\s*月\s*(\d{1,2})\s*[日号]?`)
	reCNMonthDay    = regexp.MustCompile(`(\d{1,2})\s*月\s*(\d{1,2})\s*[日号]`)
	reENMonthDate1  = regexp.MustCompile(`(?i)\b(Jan(?:uary)?|Feb(?:ruary)?|Mar(?:ch)?|Apr(?:il)?|May|Jun(?:e)?|Jul(?:y)?|Aug(?:ust)?|Sep(?:t(?:ember)?)?|Oct(?:ober)?|Nov(?:ember)?|Dec(?:ember)?)\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(20\d{2})\b`)
	reENMonthDate2  = regexp.MustCompile(`(?i)\b(\d{1,2})(?:st|nd|rd|th)?\s+(Jan(?:uary)?|Feb(?:ruary)?|Mar(?:ch)?|Apr(?:il)?|May|Jun(?:e)?|Jul(?:y)?|Aug(?:ust)?|Sep(?:t(?:ember)?)?|Oct(?:ober)?|Nov(?:ember)?|Dec(?:ember)?),?\s+(20\d{2})\b`)
	reRelDaysCN     = regexp.MustCompile(`(\d{1,3})\s*天(?:后|内|之内)`)
	reRelWeekCN     = regexp.MustCompile(`(本|这|下)\s*周([一二三四五六日天])`)
	reSKUExplicit   = regexp.MustCompile(`(?i)(?:SKU|型号|货号|料号|编码|Model)\s*[:：#]?\s*([A-Za-z0-9][A-Za-z0-9\-_./]{1,31})`)
	reSKUParen      = regexp.MustCompile(`[（(]\s*(?:SKU|型号|货号|料号)\s*[:：]?\s*([A-Za-z0-9][A-Za-z0-9\-_./]{1,31})\s*[）)]`)
	reSKUToken      = regexp.MustCompile(`^[A-Z]{1,5}[-_][A-Z0-9\-_]{1,16}$`)
	reChatHeader    = regexp.MustCompile(`^\s*(?:\[\d{4}[-/]\d{1,2}[-/]\d{1,2}\s+\d{1,2}:\d{2}(?::\d{2})?\]\s*)?([^:\n：]{1,40}?)(?:\s+\d{1,2}:\d{2}(?::\d{2})?)?\s*[:：]\s*$`)
	reChatParenCo   = regexp.MustCompile(`^(.+?)[（(]([^（）()]{2,30})[）)]$`)
	reVoiceCustomer = regexp.MustCompile(`(?:刚才|刚刚|刚|今天|昨天)?(?:跟|和|收到|接到|来自)?\s*([\p{Han}A-Za-z0-9]{2,20}(?:有限公司|科技|贸易|电子|机械|纺织|实业|电商|商贸|集团|工厂|公司|物流|外贸|医药|建材|食品|制造))的?([\p{Han}]{1,3}(?:总|经理|主管|先生|女士|老板))?`)
	reVoiceContact  = regexp.MustCompile(`(?:收货人|联系人|找|对接)\s*[:：是为]?\s*([\p{Han}]{2,4})`)
	reEmailWeCo     = regexp.MustCompile(`(?i)\bWe\s*\(([^()]{2,60})\)`)
	reEmailByDate   = regexp.MustCompile(`(?i)(?:delivery\s+by|ship\s+by|deliver(?:y)?\s+before|by|before|于|在)\s*((?:20\d{2}[-/.年]\d{1,2}[-/.月]\d{1,2}[日号]?)|(?:\d{1,2}月\d{1,2}[日号])|(?:(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]*\s+\d{1,2},?\s+20\d{2})|(?:\d{1,2}\s+(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]*\s+20\d{2}))`)

	// Item line patterns
	// Pattern A: English / mixed bullet or numbered line with qty x/@ price (= subtotal)
	reItemEn = regexp.MustCompile(`(?i)^(?:[\-\*•]|\d+[.)、])?\s*(.+?)\s*[-–—:,，]?\s*(\d[\d,]*)\s*(pcs|pc|units?|sets?|boxes?|cartons?|ctns?|kg|g|m|meters?|rolls?|pairs?|packs?|lots?|件|台|个|箱|套|批|米|公斤|千克|支|把|条|袋|瓶|盒)\s*(?:[x×\*@]|单价)\s*(?:RMB|CNY|USD|EUR|GBP|HKD|JPY|US\$|HK\$|JP¥|￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?)\s*(?:元|块|CNY|RMB|USD|EUR|GBP|HKD|JPY)?(?:\s*(?:=|小计|金额|共)\s*(?:RMB|CNY|USD|EUR|GBP|HKD|JPY|US\$|HK\$|JP¥|￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?))?`)
	// Pattern B: Structured Chinese/bilingual key-value item line (数量..., 单价..., [小计...], [成本...])
	reItemKVQty   = regexp.MustCompile(`(?i)(?:数量|Qty|Quantity)\s*[:：是为]?\s*(\d[\d,]*)\s*(pcs|pc|units?|sets?|boxes?|cartons?|kg|m|件|台|个|箱|套|批|米|公斤|千克|支|把|条|袋|瓶|盒)?`)
	reItemKVPrice = regexp.MustCompile(`(?i)(?:单价|价格|报价|Unit\s*Price|Price)\s*[:：是为]?\s*(?:RMB|CNY|USD|EUR|GBP|HKD|JPY|US\$|HK\$|JP¥|￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?)\s*(万|千|[kK])?\s*(?:元|块|CNY|RMB|USD|EUR|GBP|HKD|JPY)?`)
	reItemKVSub   = regexp.MustCompile(`(?i)(?:小计|金额|行小计|Subtotal|Amount)\s*[:：是为]?\s*(?:RMB|CNY|USD|EUR|GBP|HKD|JPY|US\$|HK\$|JP¥|￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?)\s*(万|千|[kK])?`)
	reItemKVCost  = regexp.MustCompile(`(?i)(?:成本价|成本|进价|底价|Cost(?:\s*Price)?)\s*[:：是为]?\s*(?:RMB|CNY|USD|EUR|GBP|HKD|JPY|US\$|HK\$|JP¥|￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?)\s*(万|千|[kK])?`)
	// Pattern C: Spoken / chat inline item: "<name> <qty><unit> 单价 <price>" OR "<qty><unit><name>单价<price>"
	reItemSpokenQtyFirst  = regexp.MustCompile(`(?i)(\d[\d,]*)\s*(件|台|个|箱|套|批|米|公斤|千克|支|把|条|袋|瓶|盒|pcs|sets?|boxes?|units?)\s*([\p{Han}A-Za-z0-9\-_/（）()]{2,36}?)\s*(?:单价|每[件台个箱套米]|价格|报价|[x×\*@])\s*(?:是|为)?\s*(?:RMB|CNY|USD|EUR|GBP|HKD|JPY|US\$|HK\$|JP¥|￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?)\s*(?:元|块|美元|美金|欧元|CNY|RMB|USD|EUR)?`)
	reItemSpokenNameFirst = regexp.MustCompile(`(?i)^(?:[\-\*•]|\d+[.)、])?\s*([\p{Han}A-Za-z0-9\-_/（）():：\s]{2,48}?)\s+(\d[\d,]*)\s*(件|台|个|箱|套|批|米|公斤|千克|支|把|条|袋|瓶|盒|pcs|sets?|boxes?|units?)\s*(?:单价|价格|报价|[x×\*@])\s*(?:是|为)?\s*(?:RMB|CNY|USD|EUR|GBP|HKD|JPY|US\$|HK\$|JP¥|￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?)\s*(?:元|块|美元|美金|欧元|CNY|RMB|USD|EUR)?(?:\s*(?:小计|金额|=)\s*(?:￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?))?`)
	// Spoken per-item cost hint: "台灯是95元", "底座是40元"
	reSpokenCostPair = regexp.MustCompile(`([^\s,，。；;是为0-9:：¥￥$€£]{2,12}?)(?:成本|进价)?(?:是|为)\s*(?:￥|¥|\$|€|£)?\s*([0-9][0-9,]*(?:\.[0-9]+)?)\s*(?:元|块|美元|美金|CNY|USD)?`)
)

// ParseUnstructuredOrder deterministically extracts order fields, line items, and field-level evidence.
func ParseUnstructuredOrder(sourceType, rawText, defaultCurrency string, now time.Time) (*ParsedOrder, error) {
	sourceType = strings.ToLower(strings.TrimSpace(sourceType))
	if !isValidSourceType(sourceType) {
		return nil, fmt.Errorf("unsupported source_type %q: expected one of email, voice_transcript, ocr_text, chat_forward", sourceType)
	}
	rawText = strings.ReplaceAll(rawText, "\r\n", "\n")
	rawText = strings.ReplaceAll(rawText, "\r", "\n")
	if strings.TrimSpace(rawText) == "" {
		return nil, errors.New("raw_text must not be empty")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	out := &ParsedOrder{
		FieldEvidence: make(map[string]FieldEvidence),
	}
	lines := strings.Split(rawText, "\n")

	// 1. Detect currency.
	curr, currConf, currExcerpt, currLine := detectCurrency(rawText, lines, defaultCurrency)
	out.Currency = curr
	out.FieldEvidence["currency"] = FieldEvidence{
		Value:      curr,
		Confidence: currConf,
		Excerpt:    currExcerpt,
		SourceLine: currLine,
	}

	// 2. Extract contact email & phone.
	extractEmailAndPhone(lines, out)

	// 3. Extract customer & contact name (with source-type aware rules).
	extractCustomerAndContact(sourceType, rawText, lines, out)

	// 4. Extract delivery date.
	extractDeliveryDate(rawText, lines, now, out)

	// 5. Extract stated total (if explicitly present).
	extractStatedTotal(lines, out)

	// 6. Extract line items.
	extractLineItems(sourceType, rawText, lines, out)

	// 7. Apply any trailing spoken/general cost hints to parsed items.
	applyInlineCostHints(rawText, out)

	// 8. Compute exact total_cents from line items (or fall back to stated total if no priced lines).
	var sum int64
	for i := range out.Items {
		out.Items[i].SubtotalCents = out.Items[i].Quantity * out.Items[i].UnitPriceCents
		sum += out.Items[i].SubtotalCents
	}
	if len(out.Items) > 0 {
		out.TotalCents = sum
		out.FieldEvidence["items"] = FieldEvidence{
			Value:      fmt.Sprintf("%d item(s)", len(out.Items)),
			Confidence: itemConfidence(sourceType, out.Items),
			Excerpt:    summarizeItemExcerpts(out.Items),
		}
		out.FieldEvidence["total_cents"] = FieldEvidence{
			Value:      formatMoney(out.Currency, out.TotalCents),
			Confidence: 0.95,
			Excerpt:    fmt.Sprintf("computed from %d line item(s)", len(out.Items)),
		}
	} else if out.StatedTotalCents > 0 {
		out.TotalCents = out.StatedTotalCents
	}

	out.OverallConfidence = computeOverallConfidence(out)
	return out, nil
}

func detectCurrency(rawText string, lines []string, fallback string) (string, float64, string, int) {
	type rule struct {
		code   string
		tokens []string
	}
	rules := []rule{
		{code: "USD", tokens: []string{"USD", "US$", "$", "美元", "美金"}},
		{code: "EUR", tokens: []string{"EUR", "€", "欧元"}},
		{code: "GBP", tokens: []string{"GBP", "£", "英镑"}},
		{code: "HKD", tokens: []string{"HKD", "HK$", "港币", "港元"}},
		{code: "JPY", tokens: []string{"JPY", "JP¥", "日元"}},
		{code: "CNY", tokens: []string{"CNY", "RMB", "￥", "¥", "人民币", "元", "块"}},
	}
	for _, r := range rules {
		for idx, line := range lines {
			for _, tok := range r.tokens {
				if tok == "$" && (strings.Contains(line, "HK$") || strings.Contains(line, "US$")) {
					if tok == "$" && strings.Contains(line, "HK$") {
						continue
					}
				}
				if containsCurrencyToken(line, tok) {
					return r.code, 0.95, trimExcerpt(line, 120), idx + 1
				}
			}
		}
	}
	fb := normalizeCurrency("", fallback)
	return fb, 0.50, "default_currency fallback", 0
}

func containsCurrencyToken(line, tok string) bool {
	if tok == "元" || tok == "块" || tok == "￥" || tok == "¥" || tok == "$" || tok == "€" || tok == "£" ||
		tok == "人民币" || tok == "美元" || tok == "美金" || tok == "欧元" || tok == "英镑" || tok == "港币" || tok == "港元" || tok == "日元" {
		return strings.Contains(line, tok)
	}
	// ASCII currency codes: match case-insensitively on word boundary.
	upper := strings.ToUpper(line)
	pos := strings.Index(upper, tok)
	if pos < 0 {
		return false
	}
	beforeOK := pos == 0 || !isASCIIAlpha(upper[pos-1])
	afterIdx := pos + len(tok)
	afterOK := afterIdx >= len(upper) || !isASCIIAlpha(upper[afterIdx])
	return beforeOK && afterOK
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func extractEmailAndPhone(lines []string, out *ParsedOrder) {
	// Email address
	for idx, line := range lines {
		if m := reEmailAddr.FindString(line); m != "" {
			out.ContactEmail = m
			conf := 0.96
			out.FieldEvidence["contact_email"] = FieldEvidence{
				Value:      m,
				Confidence: conf,
				Excerpt:    trimExcerpt(line, 120),
				SourceLine: idx + 1,
			}
			break
		}
	}

	// Phone: labeled first, then CN mobile, then international phone.
	for idx, line := range lines {
		if m := rePhoneLabel.FindStringSubmatch(line); len(m) > 1 {
			phone := cleanPhone(m[1])
			if phone != "" {
				out.ContactPhone = phone
				out.FieldEvidence["contact_phone"] = FieldEvidence{
					Value:      phone,
					Confidence: 0.95,
					Excerpt:    trimExcerpt(line, 120),
					SourceLine: idx + 1,
				}
				return
			}
		}
	}
	for idx, line := range lines {
		if m := reCNMobile.FindString(line); m != "" {
			phone := cleanPhone(m)
			out.ContactPhone = phone
			out.FieldEvidence["contact_phone"] = FieldEvidence{
				Value:      phone,
				Confidence: 0.90,
				Excerpt:    trimExcerpt(line, 120),
				SourceLine: idx + 1,
			}
			return
		}
	}
	for idx, line := range lines {
		if strings.Contains(line, "+") {
			if m := reIntlPhone.FindString(line); m != "" && digitsCount(m) >= 8 {
				phone := cleanPhone(m)
				out.ContactPhone = phone
				out.FieldEvidence["contact_phone"] = FieldEvidence{
					Value:      phone,
					Confidence: 0.85,
					Excerpt:    trimExcerpt(line, 120),
					SourceLine: idx + 1,
				}
				return
			}
		}
	}
}

func cleanPhone(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ".,;，。；")
	return strings.TrimSpace(s)
}

func digitsCount(s string) int {
	n := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			n++
		}
	}
	return n
}

func extractCustomerAndContact(sourceType, rawText string, lines []string, out *ParsedOrder) {
	// 1. Explicit key-value labels (highest confidence across all sources, especially OCR/email).
	for idx, line := range lines {
		if out.CustomerName == "" {
			if m := reCustomerKV.FindStringSubmatch(strings.TrimSpace(line)); len(m) > 1 {
				val := cleanEntityValue(m[1])
				if val != "" {
					out.CustomerName = val
					out.FieldEvidence["customer_name"] = FieldEvidence{
						Value:      val,
						Confidence: 0.96,
						Excerpt:    trimExcerpt(line, 120),
						SourceLine: idx + 1,
					}
				}
			}
		}
		if out.ContactName == "" {
			if m := reContactKV.FindStringSubmatch(strings.TrimSpace(line)); len(m) > 1 {
				val := stripPhoneAndEmail(m[1])
				val = cleanEntityValue(val)
				if val != "" {
					out.ContactName = val
					out.FieldEvidence["contact_name"] = FieldEvidence{
						Value:      val,
						Confidence: 0.94,
						Excerpt:    trimExcerpt(line, 120),
						SourceLine: idx + 1,
					}
				}
			}
		}
	}

	// 2. Email From header & English "We (Company Name)" pattern.
	if sourceType == SourceTypeEmail || out.ContactName == "" || out.CustomerName == "" {
		for idx, line := range lines {
			if out.ContactName == "" {
				if m := reEmailFrom.FindStringSubmatch(line); len(m) > 1 {
					name := strings.TrimSpace(reEmailAddr.ReplaceAllString(m[1], ""))
					name = strings.Trim(name, "<>\"' \t")
					if name != "" {
						out.ContactName = name
						out.FieldEvidence["contact_name"] = FieldEvidence{
							Value:      name,
							Confidence: 0.90,
							Excerpt:    trimExcerpt(line, 120),
							SourceLine: idx + 1,
						}
					}
				}
			}
			if out.CustomerName == "" {
				if m := reEmailWeCo.FindStringSubmatch(line); len(m) > 1 {
					val := cleanEntityValue(m[1])
					if val != "" {
						out.CustomerName = val
						out.FieldEvidence["customer_name"] = FieldEvidence{
							Value:      val,
							Confidence: 0.88,
							Excerpt:    trimExcerpt(line, 120),
							SourceLine: idx + 1,
						}
					}
				}
			}
		}
	}

	// 3. Chat forward headers: e.g. "[2026-05-10 10:15] 客户-周敏（苏州锦绣纺织）:"
	if sourceType == SourceTypeChatForward || out.CustomerName == "" {
		for idx, line := range lines {
			if m := reChatHeader.FindStringSubmatch(line); len(m) > 1 {
				sender := strings.TrimSpace(m[1])
				if strings.HasPrefix(sender, "—") || strings.Contains(sender, "转发") {
					continue
				}
				if pm := reChatParenCo.FindStringSubmatch(sender); len(pm) == 3 {
					person := strings.TrimPrefix(strings.TrimSpace(pm[1]), "客户-")
					person = strings.TrimPrefix(person, "客户")
					person = strings.Trim(person, "-_ ")
					company := strings.TrimSpace(pm[2])
					if out.CustomerName == "" && company != "" {
						out.CustomerName = company
						out.FieldEvidence["customer_name"] = FieldEvidence{
							Value:      company,
							Confidence: 0.90,
							Excerpt:    trimExcerpt(line, 120),
							SourceLine: idx + 1,
						}
					}
					if out.ContactName == "" && person != "" {
						out.ContactName = person
						out.FieldEvidence["contact_name"] = FieldEvidence{
							Value:      person,
							Confidence: 0.88,
							Excerpt:    trimExcerpt(line, 120),
							SourceLine: idx + 1,
						}
					}
				}
			}
		}
	}

	// 4. Voice transcript & natural Chinese company + contact mention.
	if out.CustomerName == "" || out.ContactName == "" {
		for idx, line := range lines {
			if m := reVoiceCustomer.FindStringSubmatch(line); len(m) >= 2 {
				co := strings.TrimSpace(m[1])
				if out.CustomerName == "" && co != "" {
					out.CustomerName = co
					out.FieldEvidence["customer_name"] = FieldEvidence{
						Value:      co,
						Confidence: 0.86,
						Excerpt:    trimExcerpt(line, 120),
						SourceLine: idx + 1,
					}
				}
				if out.ContactName == "" && len(m) >= 3 && strings.TrimSpace(m[2]) != "" {
					out.ContactName = strings.TrimSpace(m[2])
					out.FieldEvidence["contact_name"] = FieldEvidence{
						Value:      out.ContactName,
						Confidence: 0.84,
						Excerpt:    trimExcerpt(line, 120),
						SourceLine: idx + 1,
					}
				}
			}
		}
	}

	// 5. Fallback spoken/chat receiver contact name (e.g. "收货人周敏 13511112222").
	if out.ContactName == "" {
		for idx, line := range lines {
			if m := reVoiceContact.FindStringSubmatch(line); len(m) > 1 {
				out.ContactName = strings.TrimSpace(m[1])
				out.FieldEvidence["contact_name"] = FieldEvidence{
					Value:      out.ContactName,
					Confidence: 0.82,
					Excerpt:    trimExcerpt(line, 120),
					SourceLine: idx + 1,
				}
				break
			}
		}
	}

	// 6. Fallback customer from email domain if still empty (lower confidence).
	if out.CustomerName == "" && out.ContactEmail != "" {
		if parts := strings.Split(out.ContactEmail, "@"); len(parts) == 2 {
			dom := strings.ToLower(parts[1])
			if !isPersonalEmailDomain(dom) {
				label := strings.Split(dom, ".")[0]
				if len(label) >= 2 {
					out.CustomerName = strings.ToUpper(label[:1]) + label[1:]
					out.FieldEvidence["customer_name"] = FieldEvidence{
						Value:      out.CustomerName,
						Confidence: 0.62,
						Excerpt:    "inferred from email domain: " + out.ContactEmail,
					}
				}
			}
		}
	}
}

func isPersonalEmailDomain(dom string) bool {
	switch dom {
	case "gmail.com", "qq.com", "163.com", "126.com", "outlook.com", "hotmail.com", "icloud.com", "yahoo.com", "foxmail.com":
		return true
	default:
		return false
	}
}

func stripPhoneAndEmail(s string) string {
	s = reEmailAddr.ReplaceAllString(s, "")
	s = rePhoneLabel.ReplaceAllString(s, "")
	s = reCNMobile.ReplaceAllString(s, "")
	s = reIntlPhone.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func cleanEntityValue(s string) string {
	s = strings.TrimSpace(s)
	// Strip trailing inline field labels like "电话：..." or "Tel: ..."
	for _, sep := range []string{"电话：", "电话:", "手机：", "手机:", "Tel:", "Phone:", "Email:", "邮箱：", "邮箱:"} {
		if idx := strings.Index(s, sep); idx > 0 {
			s = s[:idx]
		}
	}
	s = strings.Trim(s, " \t,，。.;；:：\"'")
	return strings.TrimSpace(s)
}

func extractDeliveryDate(rawText string, lines []string, now time.Time, out *ParsedOrder) {
	// 1. Explicit delivery key-value lines.
	for idx, line := range lines {
		if m := reDeliveryKV.FindStringSubmatch(strings.TrimSpace(line)); len(m) > 1 {
			if norm, ok := parseDateExpression(m[1], now); ok {
				out.DeliveryDate = norm
				out.FieldEvidence["delivery_date"] = FieldEvidence{
					Value:      norm,
					Confidence: 0.95,
					Excerpt:    trimExcerpt(line, 120),
					SourceLine: idx + 1,
				}
				return
			}
		}
	}

	// 2. Contextual delivery phrases (e.g. "delivery by 2026-06-01", "5月28日前送到", "交货日期定在2026年5月20号", "5月18日发货").
	for idx, line := range lines {
		lower := strings.ToLower(line)
		// Skip email Date: header and chat timestamp headers.
		if strings.HasPrefix(lower, "date:") || reChatHeader.MatchString(line) {
			continue
		}
		isDeliveryCtx := strings.Contains(line, "交货") || strings.Contains(line, "交期") ||
			strings.Contains(line, "发货") || strings.Contains(line, "送到") ||
			strings.Contains(line, "到货") || strings.Contains(line, "交付") ||
			strings.Contains(lower, "deliver") || strings.Contains(lower, "ship by") ||
			strings.Contains(lower, "due") || strings.Contains(lower, "before") || strings.Contains(line, "前")
		if isDeliveryCtx {
			if norm, ok := parseDateExpression(line, now); ok {
				out.DeliveryDate = norm
				out.FieldEvidence["delivery_date"] = FieldEvidence{
					Value:      norm,
					Confidence: 0.88,
					Excerpt:    trimExcerpt(line, 120),
					SourceLine: idx + 1,
				}
				return
			}
		}
	}

	// 3. Fallback: English "by <date>" phrase.
	if m := reEmailByDate.FindStringSubmatch(rawText); len(m) > 1 {
		if norm, ok := parseDateExpression(m[1], now); ok {
			out.DeliveryDate = norm
			out.FieldEvidence["delivery_date"] = FieldEvidence{
				Value:      norm,
				Confidence: 0.82,
				Excerpt:    trimExcerpt(m[0], 120),
			}
		}
	}
}

func parseDateExpression(s string, now time.Time) (string, bool) {
	if m := reISODate.FindStringSubmatch(s); len(m) == 4 {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		if validYMD(y, mo, d) {
			return fmt.Sprintf("%04d-%02d-%02d", y, mo, d), true
		}
	}
	if m := reCNFullDate.FindStringSubmatch(s); len(m) == 4 {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		if validYMD(y, mo, d) {
			return fmt.Sprintf("%04d-%02d-%02d", y, mo, d), true
		}
	}
	if m := reENMonthDate1.FindStringSubmatch(s); len(m) == 4 {
		mo := parseEnglishMonth(m[1])
		d, _ := strconv.Atoi(m[2])
		y, _ := strconv.Atoi(m[3])
		if validYMD(y, mo, d) {
			return fmt.Sprintf("%04d-%02d-%02d", y, mo, d), true
		}
	}
	if m := reENMonthDate2.FindStringSubmatch(s); len(m) == 4 {
		d, _ := strconv.Atoi(m[1])
		mo := parseEnglishMonth(m[2])
		y, _ := strconv.Atoi(m[3])
		if validYMD(y, mo, d) {
			return fmt.Sprintf("%04d-%02d-%02d", y, mo, d), true
		}
	}
	if m := reCNMonthDay.FindStringSubmatch(s); len(m) == 3 {
		mo, _ := strconv.Atoi(m[1])
		d, _ := strconv.Atoi(m[2])
		y := now.Year()
		if validYMD(y, mo, d) {
			return fmt.Sprintf("%04d-%02d-%02d", y, mo, d), true
		}
	}
	if m := reRelDaysCN.FindStringSubmatch(s); len(m) == 2 {
		days, _ := strconv.Atoi(m[1])
		if days >= 0 && days <= 365 {
			t := now.AddDate(0, 0, days)
			return t.Format("2006-01-02"), true
		}
	}
	if strings.Contains(s, "明天") {
		return now.AddDate(0, 0, 1).Format("2006-01-02"), true
	}
	if strings.Contains(s, "后天") {
		return now.AddDate(0, 0, 2).Format("2006-01-02"), true
	}
	if m := reRelWeekCN.FindStringSubmatch(s); len(m) == 3 {
		targetWD := parseCNWeekday(m[2])
		curWD := int(now.Weekday())
		if curWD == 0 {
			curWD = 7
		}
		monday := now.AddDate(0, 0, -(curWD - 1))
		if m[1] == "下" {
			monday = monday.AddDate(0, 0, 7)
		}
		target := monday.AddDate(0, 0, targetWD-1)
		return target.Format("2006-01-02"), true
	}
	return "", false
}

func validYMD(y, mo, d int) bool {
	if y < 2000 || y > 2100 || mo < 1 || mo > 12 || d < 1 || d > 31 {
		return false
	}
	t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
	return t.Year() == y && int(t.Month()) == mo && t.Day() == d
}

func parseEnglishMonth(m string) int {
	switch strings.ToLower(m[:3]) {
	case "jan":
		return 1
	case "feb":
		return 2
	case "mar":
		return 3
	case "apr":
		return 4
	case "may":
		return 5
	case "jun":
		return 6
	case "jul":
		return 7
	case "aug":
		return 8
	case "sep":
		return 9
	case "oct":
		return 10
	case "nov":
		return 11
	case "dec":
		return 12
	default:
		return 0
	}
}

func parseCNWeekday(s string) int {
	switch s {
	case "一":
		return 1
	case "二":
		return 2
	case "三":
		return 3
	case "四":
		return 4
	case "五":
		return 5
	case "六":
		return 6
	default:
		return 7
	}
}

func extractStatedTotal(lines []string, out *ParsedOrder) {
	// Scan from bottom up because totals usually appear at the bottom.
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if m := reTotalLine.FindStringSubmatch(line); len(m) >= 2 {
			rawAmt := m[1]
			if len(m) >= 3 && m[2] != "" {
				rawAmt += m[2]
			}
			cents, err := parseMoneyToCents(rawAmt)
			if err == nil && cents > 0 {
				out.StatedTotalCents = cents
				out.FieldEvidence["stated_total_cents"] = FieldEvidence{
					Value:      formatMoney(out.Currency, cents),
					Confidence: 0.93,
					Excerpt:    trimExcerpt(line, 120),
					SourceLine: i + 1,
				}
				return
			}
		}
	}
}

func extractLineItems(sourceType, rawText string, lines []string, out *ParsedOrder) {
	// Strategy 1: Line-by-line structured extraction (OCR tables, email lists, KV lines, chat lines).
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || isMetadataOrHeaderLine(line) {
			continue
		}
		// 1a. Structured KV item line (e.g. "- 工业温控传感器（型号 S-100），数量 100 个，单价 120.50 元，小计 12050 元")
		if item, ok := parseKVItemLine(line); ok {
			out.Items = append(out.Items, item)
			continue
		}
		// 1b. Pipe or multi-space tabular OCR row (e.g. "精密轴承   BR-302   400   套   32.50   13000.00")
		if item, ok := parseTableItemLine(line); ok {
			out.Items = append(out.Items, item)
			continue
		}
		// 1c. English/mixed "1. SKU: BT-200 Wireless Speaker - 500 pcs x $18.50 = $9,250.00"
		if item, ok := parseEnglishItemLine(line); ok {
			out.Items = append(out.Items, item)
			continue
		}
		// 1d. Chat/Chinese name-first inline item: "纯棉坯布 SKU: FAB-01 600 米 单价 24.5元"
		if item, ok := parseSpokenNameFirstLine(line); ok {
			out.Items = append(out.Items, item)
			continue
		}
		// 1e. Spoken sentence possibly containing multiple items ("300台智能台灯单价128元，还有150个无线充电底座单价65.5元")
		if spokenItems := parseSpokenQtyFirstItems(line); len(spokenItems) > 0 {
			out.Items = append(out.Items, spokenItems...)
			continue
		}
	}

	// Strategy 2: If nothing found line-by-line (e.g. multi-line wrapped voice transcript), scan full text for spoken items.
	if len(out.Items) == 0 {
		flat := strings.Join(lines, " ")
		if spokenItems := parseSpokenQtyFirstItems(flat); len(spokenItems) > 0 {
			out.Items = append(out.Items, spokenItems...)
		}
	}
}

func isMetadataOrHeaderLine(line string) bool {
	if reCustomerKV.MatchString(line) || reContactKV.MatchString(line) ||
		reDeliveryKV.MatchString(line) || reEmailFrom.MatchString(line) ||
		reChatHeader.MatchString(line) {
		return true
	}
	lower := strings.ToLower(line)
	if strings.HasPrefix(lower, "subject:") || strings.HasPrefix(lower, "主题:") || strings.HasPrefix(lower, "主题：") ||
		strings.HasPrefix(lower, "date:") || strings.HasPrefix(lower, "日期:") || strings.HasPrefix(lower, "日期：") ||
		strings.HasPrefix(lower, "to:") || strings.HasPrefix(lower, "收件人:") || strings.HasPrefix(lower, "收件人：") {
		return true
	}
	// Table header row detection
	if (strings.Contains(line, "品名") || strings.Contains(line, "商品名称") || strings.Contains(lower, "item") || strings.Contains(lower, "description")) &&
		(strings.Contains(line, "数量") || strings.Contains(lower, "qty")) &&
		(strings.Contains(line, "单价") || strings.Contains(lower, "price")) {
		return true
	}
	// Pure total line (not an item line)
	if reTotalLine.MatchString(line) && !reItemKVQty.MatchString(line) && !reItemKVPrice.MatchString(line) &&
		!reItemSpokenQtyFirst.MatchString(line) && !reItemEn.MatchString(line) {
		return true
	}
	return false
}

func parseKVItemLine(line string) (LineItem, bool) {
	qtyM := reItemKVQty.FindStringSubmatch(line)
	priceM := reItemKVPrice.FindStringSubmatch(line)
	if len(qtyM) < 2 || len(priceM) < 2 {
		return LineItem{}, false
	}
	qty, err := parseQuantity(qtyM[1])
	if err != nil || qty <= 0 {
		return LineItem{}, false
	}
	priceRaw := priceM[1]
	if len(priceM) >= 3 && priceM[2] != "" {
		priceRaw += priceM[2]
	}
	unitPrice, err := parseMoneyToCents(priceRaw)
	if err != nil || unitPrice <= 0 {
		return LineItem{}, false
	}
	unit := "件"
	if len(qtyM) >= 3 && strings.TrimSpace(qtyM[2]) != "" {
		unit = strings.TrimSpace(qtyM[2])
	}
	var statedSub int64
	if subM := reItemKVSub.FindStringSubmatch(line); len(subM) >= 2 {
		subRaw := subM[1]
		if len(subM) >= 3 && subM[2] != "" {
			subRaw += subM[2]
		}
		if c, e := parseMoneyToCents(subRaw); e == nil && c > 0 {
			statedSub = c
		}
	}
	var costPrice int64
	if costM := reItemKVCost.FindStringSubmatch(line); len(costM) >= 2 {
		costRaw := costM[1]
		if len(costM) >= 3 && costM[2] != "" {
			costRaw += costM[2]
		}
		if c, e := parseMoneyToCents(costRaw); e == nil && c > 0 {
			costPrice = c
		}
	}

	// Name is the prefix before 数量 / Qty
	qtyIdx := reItemKVQty.FindStringIndex(line)
	prefix := strings.TrimSpace(line)
	if qtyIdx != nil && qtyIdx[0] > 0 {
		prefix = strings.TrimSpace(line[:qtyIdx[0]])
	}
	sku, name := extractSKUAndCleanName(prefix)
	if name == "" {
		return LineItem{}, false
	}
	return LineItem{
		SKU:                 sku,
		Name:                name,
		Quantity:            qty,
		Unit:                unit,
		UnitPriceCents:      unitPrice,
		CostPriceCents:      costPrice,
		StatedSubtotalCents: statedSub,
		SubtotalCents:       qty * unitPrice,
		Evidence:            trimExcerpt(line, 140),
	}, true
}

func parseTableItemLine(line string) (LineItem, bool) {
	var cols []string
	if strings.Contains(line, "|") {
		parts := strings.Split(line, "|")
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				cols = append(cols, t)
			}
		}
	} else if strings.Contains(line, "\t") {
		parts := strings.Split(line, "\t")
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				cols = append(cols, t)
			}
		}
	} else if strings.Contains(line, "  ") {
		cols = splitMultiSpace(line)
	}
	if len(cols) < 4 {
		return LineItem{}, false
	}

	// Support common table shapes:
	// 6 cols: [Name, SKU, Qty, Unit, UnitPrice, Subtotal]
	// 5 cols: [Name, SKU, Qty, UnitPrice, Subtotal] or [Name, Qty, Unit, UnitPrice, Subtotal]
	// 4 cols: [Name, Qty, UnitPrice, Subtotal] or [Name, Qty, Unit, UnitPrice]
	name := cleanItemPrefix(cols[0])
	if name == "" || isNumericOnly(name) {
		return LineItem{}, false
	}

	var sku, unit string
	var qty, unitPrice, statedSub int64
	unit = "件"

	if len(cols) >= 6 {
		if q, err := parseQuantity(cols[2]); err == nil && q > 0 {
			if up, err2 := parseMoneyToCents(cols[4]); err2 == nil && up > 0 {
				sku = strings.TrimSpace(cols[1])
				qty = q
				unit = strings.TrimSpace(cols[3])
				unitPrice = up
				if sub, err3 := parseMoneyToCents(cols[5]); err3 == nil && sub > 0 {
					statedSub = sub
				}
			}
		}
	}
	if qty == 0 && len(cols) == 5 {
		// Try [Name, Qty, Unit, UnitPrice, Subtotal]
		if q, err := parseQuantity(cols[1]); err == nil && q > 0 {
			if up, err2 := parseMoneyToCents(cols[3]); err2 == nil && up > 0 {
				qty = q
				unit = strings.TrimSpace(cols[2])
				unitPrice = up
				if sub, err3 := parseMoneyToCents(cols[4]); err3 == nil && sub > 0 {
					statedSub = sub
				}
			}
		}
		// Try [Name, SKU, Qty, UnitPrice, Subtotal]
		if qty == 0 {
			if q, err := parseQuantity(cols[2]); err == nil && q > 0 {
				if up, err2 := parseMoneyToCents(cols[3]); err2 == nil && up > 0 {
					sku = strings.TrimSpace(cols[1])
					qty = q
					unitPrice = up
					if sub, err3 := parseMoneyToCents(cols[4]); err3 == nil && sub > 0 {
						statedSub = sub
					}
				}
			}
		}
	}
	if qty == 0 && len(cols) == 4 {
		// Try [Name, Qty, UnitPrice, Subtotal]
		if q, err := parseQuantity(cols[1]); err == nil && q > 0 {
			if up, err2 := parseMoneyToCents(cols[2]); err2 == nil && up > 0 {
				qty = q
				unitPrice = up
				if sub, err3 := parseMoneyToCents(cols[3]); err3 == nil && sub > 0 {
					statedSub = sub
				}
			}
		}
		// Try [Name, Qty, Unit, UnitPrice]
		if qty == 0 {
			if q, err := parseQuantity(cols[1]); err == nil && q > 0 {
				if up, err2 := parseMoneyToCents(cols[3]); err2 == nil && up > 0 {
					qty = q
					unit = strings.TrimSpace(cols[2])
					unitPrice = up
				}
			}
		}
	}

	if qty <= 0 || unitPrice <= 0 {
		return LineItem{}, false
	}
	if sku == "" {
		sku, name = extractSKUAndCleanName(name)
	}
	if unit == "" {
		unit = "件"
	}
	return LineItem{
		SKU:                 sku,
		Name:                name,
		Quantity:            qty,
		Unit:                unit,
		UnitPriceCents:      unitPrice,
		StatedSubtotalCents: statedSub,
		SubtotalCents:       qty * unitPrice,
		Evidence:            trimExcerpt(line, 140),
	}, true
}

func parseEnglishItemLine(line string) (LineItem, bool) {
	m := reItemEn.FindStringSubmatch(line)
	if len(m) < 5 {
		return LineItem{}, false
	}
	qty, err := parseQuantity(m[2])
	if err != nil || qty <= 0 {
		return LineItem{}, false
	}
	unitPrice, err := parseMoneyToCents(m[4])
	if err != nil || unitPrice <= 0 {
		return LineItem{}, false
	}
	var statedSub int64
	if len(m) >= 6 && strings.TrimSpace(m[5]) != "" {
		if c, e := parseMoneyToCents(m[5]); e == nil && c > 0 {
			statedSub = c
		}
	}
	var costPrice int64
	if costM := reItemKVCost.FindStringSubmatch(line); len(costM) >= 2 {
		if c, e := parseMoneyToCents(costM[1]); e == nil && c > 0 {
			costPrice = c
		}
	}
	sku, name := extractSKUAndCleanName(m[1])
	if name == "" {
		return LineItem{}, false
	}
	return LineItem{
		SKU:                 sku,
		Name:                name,
		Quantity:            qty,
		Unit:                strings.TrimSpace(m[3]),
		UnitPriceCents:      unitPrice,
		CostPriceCents:      costPrice,
		StatedSubtotalCents: statedSub,
		SubtotalCents:       qty * unitPrice,
		Evidence:            trimExcerpt(line, 140),
	}, true
}

func parseSpokenNameFirstLine(line string) (LineItem, bool) {
	m := reItemSpokenNameFirst.FindStringSubmatch(line)
	if len(m) < 5 {
		return LineItem{}, false
	}
	qty, err := parseQuantity(m[2])
	if err != nil || qty <= 0 {
		return LineItem{}, false
	}
	unitPrice, err := parseMoneyToCents(m[4])
	if err != nil || unitPrice <= 0 {
		return LineItem{}, false
	}
	var statedSub int64
	if len(m) >= 6 && strings.TrimSpace(m[5]) != "" {
		if c, e := parseMoneyToCents(m[5]); e == nil && c > 0 {
			statedSub = c
		}
	}
	var costPrice int64
	if costM := reItemKVCost.FindStringSubmatch(line); len(costM) >= 2 {
		if c, e := parseMoneyToCents(costM[1]); e == nil && c > 0 {
			costPrice = c
		}
	}
	sku, name := extractSKUAndCleanName(m[1])
	if name == "" {
		return LineItem{}, false
	}
	return LineItem{
		SKU:                 sku,
		Name:                name,
		Quantity:            qty,
		Unit:                strings.TrimSpace(m[3]),
		UnitPriceCents:      unitPrice,
		CostPriceCents:      costPrice,
		StatedSubtotalCents: statedSub,
		SubtotalCents:       qty * unitPrice,
		Evidence:            trimExcerpt(line, 140),
	}, true
}

func parseSpokenQtyFirstItems(text string) []LineItem {
	matches := reItemSpokenQtyFirst.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	items := make([]LineItem, 0, len(matches))
	for _, m := range matches {
		if len(m) < 5 {
			continue
		}
		qty, err := parseQuantity(m[1])
		if err != nil || qty <= 0 {
			continue
		}
		unitPrice, err := parseMoneyToCents(m[4])
		if err != nil || unitPrice <= 0 {
			continue
		}
		sku, name := extractSKUAndCleanName(m[3])
		if name == "" {
			continue
		}
		items = append(items, LineItem{
			SKU:            sku,
			Name:           name,
			Quantity:       qty,
			Unit:           strings.TrimSpace(m[2]),
			UnitPriceCents: unitPrice,
			SubtotalCents:  qty * unitPrice,
			Evidence:       trimExcerpt(m[0], 140),
		})
	}
	return items
}

func applyInlineCostHints(rawText string, out *ParsedOrder) {
	if len(out.Items) == 0 {
		return
	}
	// If single item and text has a simple cost phrase ("成本72块" / "成本价60元" / "cost $12")
	if len(out.Items) == 1 && out.Items[0].CostPriceCents == 0 {
		if m := reItemKVCost.FindStringSubmatch(rawText); len(m) >= 2 {
			raw := m[1]
			if len(m) >= 3 && m[2] != "" {
				raw += m[2]
			}
			if c, err := parseMoneyToCents(raw); err == nil && c > 0 {
				out.Items[0].CostPriceCents = c
				return
			}
		}
	}
	// Multi-item spoken cost clause: e.g. "成本这边台灯是95元底座是40元"
	lower := strings.ToLower(rawText)
	costIdx := strings.Index(rawText, "成本")
	if costIdx < 0 {
		costIdx = strings.Index(lower, "cost")
	}
	if costIdx < 0 {
		return
	}
	costTail := rawText[costIdx:]
	pairs := reSpokenCostPair.FindAllStringSubmatch(costTail, -1)
	for _, pm := range pairs {
		if len(pm) < 3 {
			continue
		}
		kw := strings.TrimSpace(pm[1])
		kw = strings.TrimPrefix(kw, "成本这边")
		kw = strings.TrimPrefix(kw, "成本")
		kw = strings.TrimPrefix(kw, "这边")
		kw = strings.TrimSpace(kw)
		if len([]rune(kw)) < 2 {
			continue
		}
		costCents, err := parseMoneyToCents(pm[2])
		if err != nil || costCents <= 0 {
			continue
		}
		for i := range out.Items {
			if out.Items[i].CostPriceCents == 0 && (strings.Contains(out.Items[i].Name, kw) || strings.Contains(kw, out.Items[i].Name)) {
				out.Items[i].CostPriceCents = costCents
				break
			}
		}
	}
}

func extractSKUAndCleanName(raw string) (string, string) {
	s := cleanItemPrefix(raw)
	var sku string
	if m := reSKUParen.FindStringSubmatch(s); len(m) > 1 {
		sku = strings.TrimSpace(m[1])
		s = reSKUParen.ReplaceAllString(s, " ")
	} else if m := reSKUExplicit.FindStringSubmatch(s); len(m) > 1 {
		sku = strings.TrimSpace(m[1])
		s = reSKUExplicit.ReplaceAllString(s, " ")
	}
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Trim(s, " \t-–—:,，。.;；()（）")

	// Also detect leading standalone SKU token like "BL-400 Wireless Speaker"
	if sku == "" {
		fields := strings.Fields(s)
		if len(fields) >= 2 && reSKUToken.MatchString(fields[0]) {
			sku = fields[0]
			s = strings.TrimSpace(strings.Join(fields[1:], " "))
		}
	}
	return sku, s
}

func cleanItemPrefix(s string) string {
	s = strings.TrimSpace(s)
	// Strip leading bullets or list indices like "1.", "2)", "-", "•"
	for {
		trimmed := strings.TrimLeft(s, " \t-*•·")
		if trimmed != s {
			s = trimmed
			continue
		}
		if len(s) >= 2 && s[0] >= '0' && s[0] <= '9' {
			i := 0
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
			if i < len(s) && (s[i] == '.' || s[i] == ')') {
				s = strings.TrimSpace(s[i+1:])
				continue
			}
			if strings.HasPrefix(s[i:], "、") {
				s = strings.TrimSpace(s[i+len("、"):])
				continue
			}
		}
		break
	}
	return strings.Trim(s, " \t,，。.;；:：-–—")
}

func splitMultiSpace(line string) []string {
	var cols []string
	var cur strings.Builder
	spaces := 0
	for _, r := range line {
		if r == ' ' || r == '\t' || r == '\u3000' {
			spaces++
			if spaces >= 2 && cur.Len() > 0 {
				cols = append(cols, strings.TrimSpace(cur.String()))
				cur.Reset()
			}
		} else {
			if spaces == 1 && cur.Len() > 0 {
				cur.WriteByte(' ')
			}
			spaces = 0
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		cols = append(cols, strings.TrimSpace(cur.String()))
	}
	return cols
}

func isNumericOnly(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && r != '.' && r != ',' && r != '-' {
			return false
		}
	}
	return true
}

func parseQuantity(raw string) (int64, error) {
	s := strings.TrimSpace(strings.ReplaceAll(raw, ",", ""))
	if s == "" {
		return 0, errors.New("empty quantity")
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid quantity %q: %w", raw, err)
	}
	if v <= 0 {
		return 0, fmt.Errorf("quantity must be positive, got %d", v)
	}
	return v, nil
}

// parseMoneyToCents converts a decimal money string into exact integer cents (minor units)
// using pure string/integer arithmetic (zero float64 rounding errors).
func parseMoneyToCents(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty money value")
	}
	// Strip known currency labels and separators.
	replacer := strings.NewReplacer(
		",", "", " ", "", "\t", "",
		"US$", "", "HK$", "", "JP¥", "",
		"RMB", "", "CNY", "", "USD", "", "EUR", "", "GBP", "", "HKD", "", "JPY", "",
		"rmb", "", "cny", "", "usd", "", "eur", "", "gbp", "", "hkd", "", "jpy", "",
		"￥", "", "¥", "", "$", "", "€", "", "£", "",
		"人民币", "", "美元", "", "美金", "", "欧元", "", "英镑", "", "港币", "", "港元", "", "日元", "",
		"元", "", "块", "",
	)
	s = replacer.Replace(s)
	if s == "" {
		return 0, fmt.Errorf("no digits in money value %q", raw)
	}

	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}

	// Detect scale suffix (万 = 10^4, 千/k/K = 10^3) as decimal point shift.
	shiftRight := 2 // default shift to convert major units -> cents (x100)
	switch {
	case strings.HasSuffix(s, "万"):
		shiftRight += 4
		s = strings.TrimSuffix(s, "万")
	case strings.HasSuffix(s, "千"):
		shiftRight += 3
		s = strings.TrimSuffix(s, "千")
	case strings.HasSuffix(s, "k") || strings.HasSuffix(s, "K"):
		shiftRight += 3
		s = s[:len(s)-1]
	}

	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, fmt.Errorf("invalid money format %q", raw)
	}
	intPart := parts[0]
	fracPart := ""
	if len(parts) == 2 {
		fracPart = parts[1]
	}
	if intPart == "" && fracPart == "" {
		return 0, fmt.Errorf("invalid money format %q", raw)
	}
	for _, r := range intPart {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("invalid digit in %q", raw)
		}
	}
	for _, r := range fracPart {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("invalid fractional digit in %q", raw)
		}
	}

	// Combine digits and shift decimal point right by shiftRight places.
	digits := intPart + fracPart
	fracLen := len(fracPart)
	var scaled string
	var roundUp bool
	if shiftRight >= fracLen {
		scaled = digits + strings.Repeat("0", shiftRight-fracLen)
	} else {
		cut := len(digits) - (fracLen - shiftRight)
		scaled = digits[:cut]
		if cut < len(digits) && digits[cut] >= '5' {
			roundUp = true
		}
	}
	scaled = strings.TrimLeft(scaled, "0")
	if scaled == "" {
		scaled = "0"
	}
	val, err := strconv.ParseInt(scaled, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("money overflow %q: %w", raw, err)
	}
	if roundUp {
		val++
	}
	if neg {
		val = -val
	}
	return val, nil
}

func itemConfidence(sourceType string, items []LineItem) float64 {
	if len(items) == 0 {
		return 0
	}
	switch sourceType {
	case SourceTypeEmail:
		return 0.92
	case SourceTypeOCRText:
		return 0.88
	case SourceTypeChatForward:
		return 0.86
	case SourceTypeVoiceTranscript:
		return 0.82
	default:
		return 0.80
	}
}

func summarizeItemExcerpts(items []LineItem) string {
	parts := make([]string, 0, len(items))
	for i, it := range items {
		if i >= 3 {
			parts = append(parts, fmt.Sprintf("...+%d more", len(items)-3))
			break
		}
		if it.Evidence != "" {
			parts = append(parts, it.Evidence)
		} else {
			parts = append(parts, it.Name)
		}
	}
	return strings.Join(parts, " | ")
}

func computeOverallConfidence(out *ParsedOrder) float64 {
	// Weighted average across key fields: customer(0.25), items(0.35), contact(0.15), delivery_date(0.15), currency(0.10)
	var score float64
	if ev, ok := out.FieldEvidence["customer_name"]; ok {
		score += 0.25 * ev.Confidence
	}
	if ev, ok := out.FieldEvidence["items"]; ok {
		score += 0.35 * ev.Confidence
	}
	contactConf := 0.0
	if ev, ok := out.FieldEvidence["contact_phone"]; ok && ev.Confidence > contactConf {
		contactConf = ev.Confidence
	}
	if ev, ok := out.FieldEvidence["contact_email"]; ok && ev.Confidence > contactConf {
		contactConf = ev.Confidence
	}
	if ev, ok := out.FieldEvidence["contact_name"]; ok && ev.Confidence*0.8 > contactConf {
		contactConf = ev.Confidence * 0.8
	}
	score += 0.15 * contactConf
	if ev, ok := out.FieldEvidence["delivery_date"]; ok {
		score += 0.15 * ev.Confidence
	}
	if ev, ok := out.FieldEvidence["currency"]; ok {
		score += 0.10 * ev.Confidence
	}
	return math.Round(score*100) / 100
}

func trimExcerpt(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}
