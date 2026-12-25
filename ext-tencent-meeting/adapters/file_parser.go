package adapters

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
)

// ParserState represents the deterministic 4-state machine for Tencent Meeting exports.
type ParserState int

const (
	StateHeader ParserState = iota
	StateAISummary
	StateChaptersAndTodos
	StateTranscript
)

// String returns the human-readable parser state name.
func (s ParserState) String() string {
	switch s {
	case StateHeader:
		return "Header"
	case StateAISummary:
		return "AISummary"
	case StateChaptersAndTodos:
		return "ChaptersAndTodos"
	case StateTranscript:
		return "Transcript"
	default:
		return "Unknown"
	}
}

// FileParseOptions configures Mode 4 file parsing.
type FileParseOptions struct {
	Filename      string
	ContentType   string
	SpaceSlug     string
	TitleOverride string
	ConsentMeta   normalizer.ConsentMeta
	SourcePerms   *normalizer.SourcePermissions
}

const (
	docxMaxArchiveBytes      int64   = 32 << 20
	docxMaxUncompressedBytes int64   = 64 << 20
	docxMaxEntryBytes        int64   = 16 << 20
	docxMaxEntries           int     = 512
	docxMaxCompressionRatio  float64 = 100.0
	docxMinRatioCheckBytes   int64   = 4096
)

var (
	// Format/timestamp regexes
	reBracketedTSLine = regexp.MustCompile(`^\s*\[(\d{1,2}:\d{2}(?::\d{2})?(?:[.,]\d{1,3})?)\]\s*(.+)$`)
	reLeadingTSLine   = regexp.MustCompile(`^\s*(\d{1,2}:\d{2}(?::\d{2})?(?:[.,]\d{1,3})?)\s+(.+)$`)
	reSpeakerThenTS   = regexp.MustCompile(`^\s*([^\s:：\[\]()（）]{1,24}(?:\s+[^\s:：\[\]()（）]{1,16}){0,2})\s+[\[(（]?(\d{1,2}:\d{2}(?::\d{2})?(?:[.,]\d{1,3})?)[\])）]?\s*$`)
	reSpeakerThenDate = regexp.MustCompile(`^\s*([^\s:：\[\]()（）]{1,24}(?:\s+[^\s:：\[\]()（）]{1,16}){0,2})\s+\d{4}[-/.]\d{1,2}[-/.]\d{1,2}\s+(\d{1,2}:\d{2}(?::\d{2})?)\s*$`)

	reSubtitleRange = regexp.MustCompile(`^\s*(\d{1,2}:\d{2}(?::\d{2})?(?:[.,]\d{1,3})?)\s*-->\s*(\d{1,2}:\d{2}(?::\d{2})?(?:[.,]\d{1,3})?)`)
	reVTTVoiceTag   = regexp.MustCompile(`(?s)^\s*<v(?:\.[^>\s]+)*\s+([^>]+)>(.*?)(?:</v>)?\s*$`)
	reHTMLTag       = regexp.MustCompile(`</?[A-Za-z][^>]*>`)

	reHeaderKV       = regexp.MustCompile(`^\s*(会议主题|主题|标题|会议名称|Meeting\s*Topic|Topic|Title|会议号|会议ID|Meeting\s*ID|Meeting\s*Code|会议时间|开始时间|时间|Date|Time|Start\s*Time|会议时长|时长|Duration|参会人|参会人员|与会人|主持人|Participants|Attendees|Host|录制ID|Record\s*File\s*ID|分享链接|Share\s*URL)\s*[:：]\s*(.+)$`)
	reKeywordsKV     = regexp.MustCompile(`(?i)^\s*(?:关键词|核心词|Keywords?|Tags?)\s*[:：]\s*(.+)$`)
	reChapterWithTS  = regexp.MustCompile(`^\s*(?:[-*•]\s*|\d+[.)、]\s*)?[\[(（]?(\d{1,2}:\d{2}(?::\d{2})?)[\])）]?\s*(.+)$`)
	reChapterTrailTS = regexp.MustCompile(`^\s*(?:[-*•]\s*|\d+[.)、]\s*)?(.+?)\s*[\[(（](\d{1,2}:\d{2}(?::\d{2})?)(?:\s*[-–—~]\s*(\d{1,2}:\d{2}(?::\d{2})?))?[\])）]\s*$`)
	reTodoBullet     = regexp.MustCompile(`^\s*(?:[-*•]\s*(?:\[[ xX]\]\s*)?|\d+[.)、]\s*(?:\[[ xX]\]\s*)?|\[[ xX]\]\s*)(.+)$`)
	reInlineAssignee = regexp.MustCompile(`(?i)(?:负责人|责任人|指派|处理人|Owner|Assignee)\s*[:：]\s*([^，,；;）)\]|]+)`)
	reInlineDue      = regexp.MustCompile(`(?i)(?:截止日期|截止时间|截止|完成时间|期限|Due(?:\s*Date)?|Deadline)\s*[:：]\s*([^，,；;）)\]|]+)`)
	reInlineStatus   = regexp.MustCompile(`(?i)(?:状态|进度|Status)\s*[:：]\s*([^，,；;）)\]|]+)`)
	reShareURLID     = regexp.MustCompile(`meeting\.tencent\.com/(?:cw|crm|ct|v2/cloud-record/share)/([A-Za-z0-9_-]+)`)
	reDurationCN     = regexp.MustCompile(`(?:(\d+)\s*小时)?\s*(?:(\d+)\s*分(?:钟)?)?\s*(?:(\d+)\s*秒)?`)
	reURLScheme      = regexp.MustCompile(`(?i)\b(?:https?|ftp|ws|wss|fdb|mailto)://`)
	rePDFStreamBlock = regexp.MustCompile(`(?s)stream\r?\n(.*?)\r?\nendstream`)
	rePDFBTETBlock   = regexp.MustCompile(`(?s)\bBT\b(.*?)\bET\b`)
)

// proseLeadIns lists common sentence lead-in words that precede colons inside normal body text
// and must never be misclassified as speaker names.
var proseLeadIns = map[string]struct{}{
	"注意": {}, "注意事项": {}, "提示": {}, "温馨提示": {}, "重要提示": {},
	"说明": {}, "重点说明": {}, "补充说明": {}, "特别说明": {}, "重点": {},
	"原因": {}, "原因如下": {}, "结论": {}, "总结": {}, "小结": {},
	"比如": {}, "例如": {}, "举例": {}, "备注": {}, "附注": {}, "参考": {},
	"步骤": {}, "方案": {}, "目标": {}, "问题": {}, "建议": {}, "如下": {},
	"详见": {}, "要点": {}, "风险": {}, "背景": {}, "现状": {}, "进展": {},
	"核心": {}, "关键": {}, "链接": {}, "地址": {}, "时间": {}, "日期": {},
	"第一": {}, "第二": {}, "第三": {}, "第四": {}, "第五": {},
	"note": {}, "notes": {}, "tip": {}, "tips": {}, "warning": {},
	"caution": {}, "important": {}, "example": {}, "reason": {},
	"conclusion": {}, "summary": {}, "result": {}, "action": {},
	"todo": {}, "link": {}, "url": {}, "http": {}, "https": {},
	"error": {}, "status": {}, "step": {}, "steps": {}, "agenda": {},
	"decision": {}, "risk": {}, "issue": {}, "update": {}, "context": {},
}

// docBlock represents a unified document element (either a paragraph or a structured table).
type docBlock struct {
	IsTable   bool
	IsHeading bool
	Text      string
	Rows      [][]string
}

// DetectFileFormat determines the canonical file extension ("docx", "srt", "vtt", "pdf", "txt")
// from filename, content-type, and magic bytes.
func DetectFileFormat(filename, contentType string, data []byte) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(strings.TrimSpace(filename)), "."))
	switch ext {
	case "docx", "srt", "vtt", "pdf", "txt", "md", "text":
		if ext == "md" || ext == "text" {
			return "txt"
		}
		return ext
	}

	ct := strings.ToLower(strings.TrimSpace(contentType))
	switch {
	case strings.Contains(ct, "wordprocessingml") || strings.Contains(ct, "msword"):
		return "docx"
	case strings.Contains(ct, "pdf"):
		return "pdf"
	case strings.Contains(ct, "vtt"):
		return "vtt"
	case strings.Contains(ct, "subrip") || strings.Contains(ct, "srt"):
		return "srt"
	}

	trimmed := bytes.TrimSpace(data)
	switch {
	case len(trimmed) >= 4 && bytes.Equal(trimmed[:4], []byte{'P', 'K', 0x03, 0x04}):
		return "docx"
	case bytes.HasPrefix(trimmed, []byte("%PDF-")):
		return "pdf"
	case bytes.HasPrefix(bytes.TrimPrefix(trimmed, []byte{0xEF, 0xBB, 0xBF}), []byte("WEBVTT")):
		return "vtt"
	case reSubtitleRange.Match(trimmed):
		return "srt"
	default:
		return "txt"
	}
}

// ParseMeetingFile parses Tencent Meeting exported files (.docx, .txt, .srt, .vtt, .pdf)
// into a sanitized CanonicalMeetingPayload using a deterministic 4-state parser.
func ParseMeetingFile(data []byte, opts FileParseOptions) (*normalizer.CanonicalMeetingPayload, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("meeting file is empty")
	}

	format := DetectFileFormat(opts.Filename, opts.ContentType, data)
	var (
		payload *normalizer.CanonicalMeetingPayload
		err     error
	)

	switch format {
	case "docx":
		blocks, derr := extractDocxBlocks(data)
		if derr != nil {
			return nil, derr
		}
		payload = parseFourStateBlocks(blocks, normalizer.QualityDocxOrSubtitle)
	case "srt":
		payload, err = parseSRT(string(data))
		if err != nil {
			return nil, err
		}
	case "vtt":
		payload, err = parseVTT(string(data))
		if err != nil {
			return nil, err
		}
	case "pdf":
		extracted, perr := extractPDFText(data)
		if perr != nil {
			return nil, perr
		}
		blocks := textToDocBlocks(extracted)
		payload = parseFourStateBlocks(blocks, normalizer.QualityPDFOrPlainText)
	case "txt":
		blocks := textToDocBlocks(string(data))
		payload = parseFourStateBlocks(blocks, normalizer.QualityPDFOrPlainText)
	default:
		return nil, fmt.Errorf("unsupported file format %q", format)
	}

	return finalizeParsedFilePayload(payload, format, opts)
}

// ParseMeetingText parses raw text/subtitle content directly when bytes are already in memory.
func ParseMeetingText(raw string, format string, opts FileParseOptions) (*normalizer.CanonicalMeetingPayload, error) {
	if opts.Filename == "" && format != "" {
		opts.Filename = "meeting." + strings.TrimPrefix(strings.ToLower(format), ".")
	}
	return ParseMeetingFile([]byte(raw), opts)
}

func finalizeParsedFilePayload(p *normalizer.CanonicalMeetingPayload, format string, opts FileParseOptions) (*normalizer.CanonicalMeetingPayload, error) {
	if p == nil {
		return nil, errors.New("parser produced nil payload")
	}
	p.SchemaVersion = normalizer.SchemaVersionV1
	p.SourceChannel = normalizer.ChannelFileImport

	switch format {
	case "docx", "srt", "vtt":
		p.QualityRank = normalizer.QualityDocxOrSubtitle
	default:
		p.QualityRank = normalizer.QualityPDFOrPlainText
	}

	if title := strings.TrimSpace(normalizer.SanitizeUntrustedText(opts.TitleOverride)); title != "" {
		p.Title = title
	}
	if strings.TrimSpace(p.Title) == "" && strings.TrimSpace(opts.Filename) != "" {
		base := filepath.Base(opts.Filename)
		p.Title = strings.TrimSuffix(base, filepath.Ext(base))
	}

	p.ConsentMeta = opts.ConsentMeta
	if p.ConsentMeta.ConsentMode == "" {
		p.ConsentMeta.ConsentMode = normalizer.ConsentModeExplicitBanner
	}
	if p.ConsentMeta.RetentionPolicy == "" {
		p.ConsentMeta.RetentionPolicy = normalizer.RetentionKeep
	}

	if opts.SourcePerms != nil {
		p.SourcePerms = *opts.SourcePerms
	} else {
		p.SourcePerms = normalizer.SourcePermissions{
			DownloadAllowed: true,
			AccessLevel:     "local_export",
		}
	}

	// Ensure participants list includes unique speakers discovered in transcript.
	if len(p.Segments) > 0 {
		seen := make(map[string]struct{}, len(p.Participants))
		for _, pt := range p.Participants {
			if n := strings.TrimSpace(pt.Name); n != "" {
				seen[n] = struct{}{}
			}
		}
		for _, seg := range p.Segments {
			name := strings.TrimSpace(seg.SpeakerName)
			if name == "" || name == "Speaker" {
				continue
			}
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				p.Participants = append(p.Participants, normalizer.Participant{Name: name})
			}
		}
	}

	// Infer missing segment EndMS from subsequent segments.
	for i := range p.Segments {
		if p.Segments[i].EndMS <= p.Segments[i].StartMS {
			if i+1 < len(p.Segments) && p.Segments[i+1].StartMS > p.Segments[i].StartMS {
				p.Segments[i].EndMS = p.Segments[i+1].StartMS
			} else {
				p.Segments[i].EndMS = p.Segments[i].StartMS
			}
		}
	}

	if err := normalizer.NormalizePayload(p, opts.SpaceSlug); err != nil {
		return nil, err
	}
	return p, nil
}

func textToDocBlocks(raw string) []docBlock {
	clean := normalizer.SanitizeUntrustedText(raw)
	lines := strings.Split(clean, "\n")
	blocks := make([]docBlock, 0, len(lines))
	for _, line := range lines {
		blocks = append(blocks, docBlock{Text: line})
	}
	return blocks
}

// --- 4-State Deterministic Parser ---

func parseFourStateBlocks(blocks []docBlock, quality normalizer.SourceQualityRank) *normalizer.CanonicalMeetingPayload {
	p := &normalizer.CanonicalMeetingPayload{
		SchemaVersion: normalizer.SchemaVersionV1,
		SourceChannel: normalizer.ChannelFileImport,
		QualityRank:   quality,
		Segments:      []normalizer.TranscriptSeg{},
	}

	state := StateHeader
	inSpeakerSummaries := false
	inTodosSubSection := false
	seenTimestampedTranscript := false
	var overviewLines []string
	var pendingTwoLineSpeaker string
	var pendingTwoLineStartMS int64 = -1

	ensureAISummary := func() *normalizer.AISummary {
		if p.AISummary == nil {
			p.AISummary = &normalizer.AISummary{}
		}
		return p.AISummary
	}

	flushPendingSpeaker := func(body string) {
		body = strings.TrimSpace(normalizer.SanitizeUntrustedText(body))
		if body == "" {
			return
		}
		p.Segments = append(p.Segments, normalizer.TranscriptSeg{
			SpeakerName: strings.TrimSpace(normalizer.SanitizeUntrustedText(pendingTwoLineSpeaker)),
			StartMS:     pendingTwoLineStartMS,
			EndMS:       pendingTwoLineStartMS,
			Text:        body,
		})
		pendingTwoLineSpeaker = ""
		pendingTwoLineStartMS = -1
	}

	for _, blk := range blocks {
		if blk.IsTable {
			handleDocxTable(blk.Rows, state, p, ensureAISummary)
			continue
		}

		rawLine := normalizer.SanitizeUntrustedText(blk.Text)
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}

		// Strip leading Markdown heading hashes for section classification.
		headingCandidate := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
		if nextState, subKind, matched := matchSectionHeading(headingCandidate, blk.IsHeading || strings.HasPrefix(trimmed, "#")); matched {
			state = nextState
			inSpeakerSummaries = (subKind == "speaker_summaries")
			inTodosSubSection = (subKind == "todos")
			pendingTwoLineSpeaker = ""
			pendingTwoLineStartMS = -1
			continue
		}

		// Auto-transition to Transcript if a timestamped transcript line appears in Header/AISummary
		// (plain .txt exports without an explicit "文字记录" heading). Never hijack timestamped lines
		// inside StateChaptersAndTodos, where chapters legitimately carry timestamps like "[00:01:00] ...".
		if state == StateHeader || state == StateAISummary {
			if _, _, _, ok := tryParseTimestampedLine(trimmed); ok {
				state = StateTranscript
			} else if _, _, ok := tryParseSpeakerTimestampHeader(trimmed); ok {
				state = StateTranscript
			}
		}

		switch state {
		case StateHeader:
			parseHeaderLine(trimmed, p)

		case StateAISummary:
			if m := reKeywordsKV.FindStringSubmatch(trimmed); len(m) == 2 {
				sum := ensureAISummary()
				sum.Keywords = append(sum.Keywords, splitListItems(m[1])...)
				continue
			}
			if isSpeakerSummaryHeading(headingCandidate) {
				inSpeakerSummaries = true
				continue
			}
			if inSpeakerSummaries {
				body := strings.TrimSpace(strings.TrimLeft(trimmed, "-*• "))
				if sp, summary, ok := splitSafeSpeakerColon(body); ok {
					sum := ensureAISummary()
					sum.SpeakerSummaries = append(sum.SpeakerSummaries, normalizer.SpeakerSummary{
						SpeakerName: sp,
						Summary:     summary,
					})
					continue
				}
			}
			overviewLines = append(overviewLines, trimmed)

		case StateChaptersAndTodos:
			if isTodoHeading(headingCandidate) {
				inTodosSubSection = true
				continue
			}
			if isChapterHeading(headingCandidate) {
				inTodosSubSection = false
				continue
			}
			if inTodosSubSection {
				if item, ok := parseActionItemLine(trimmed); ok {
					sum := ensureAISummary()
					sum.ActionItems = append(sum.ActionItems, item)
					continue
				}
			}
			if ch, ok := parseChapterLine(trimmed); ok {
				p.Chapters = append(p.Chapters, ch)
				continue
			}
			if item, ok := parseActionItemLine(trimmed); ok {
				sum := ensureAISummary()
				sum.ActionItems = append(sum.ActionItems, item)
				continue
			}
			// If it's a continuation description for the last chapter, append to Summary.
			if len(p.Chapters) > 0 && !inTodosSubSection {
				last := &p.Chapters[len(p.Chapters)-1]
				if last.Summary == "" {
					last.Summary = trimmed
				} else {
					last.Summary += " " + trimmed
				}
			}

		case StateTranscript:
			// Variant 2 header line: "张三 00:01:23" (utterance follows on next line)
			if sp, startMS, ok := tryParseSpeakerTimestampHeader(trimmed); ok {
				seenTimestampedTranscript = true
				pendingTwoLineSpeaker = sp
				pendingTwoLineStartMS = startMS
				continue
			}

			// Variants 1, 3, 4: "[00:01:23] 张三：...", "00:01:23 张三: ...", "00:01:23 文本..."
			if startMS, sp, text, ok := tryParseTimestampedLine(trimmed); ok {
				seenTimestampedTranscript = true
				pendingTwoLineSpeaker = ""
				pendingTwoLineStartMS = -1
				p.Segments = append(p.Segments, normalizer.TranscriptSeg{
					SpeakerName: sp,
					StartMS:     startMS,
					EndMS:       startMS,
					Text:        text,
				})
				continue
			}

			// If we just saw a Variant 2 speaker+timestamp header, this line is its body.
			if pendingTwoLineStartMS >= 0 {
				flushPendingSpeaker(trimmed)
				continue
			}

			// Untimestamped dialogue fallback: ONLY allowed if no timestamped lines have been seen yet,
			// and strictly guarded against false-positive speaker splits on body colons.
			if !seenTimestampedTranscript {
				if sp, body, ok := splitSafeSpeakerColon(trimmed); ok {
					p.Segments = append(p.Segments, normalizer.TranscriptSeg{
						SpeakerName: sp,
						StartMS:     0,
						EndMS:       0,
						Text:        body,
					})
					continue
				}
			}

			// Otherwise, this is a continuation of the previous segment (never falsely split on colons!).
			if len(p.Segments) > 0 {
				last := &p.Segments[len(p.Segments)-1]
				if last.Text == "" {
					last.Text = trimmed
				} else {
					last.Text += "\n" + trimmed
				}
			} else {
				p.Segments = append(p.Segments, normalizer.TranscriptSeg{
					SpeakerName: "Speaker",
					StartMS:     0,
					EndMS:       0,
					Text:        trimmed,
				})
			}
		}
	}

	if len(overviewLines) > 0 {
		sum := ensureAISummary()
		sum.Overview = strings.Join(overviewLines, "\n")
	}

	return p
}

func matchSectionHeading(line string, isExplicitHeading bool) (ParserState, string, bool) {
	norm := strings.TrimSpace(strings.TrimRight(line, ":："))
	if norm == "" || len([]rune(norm)) > 36 {
		return StateHeader, "", false
	}
	lower := strings.ToLower(norm)

	// Reject lines with timestamps or long sentences.
	if strings.Contains(norm, "。") || strings.Contains(norm, "，") || strings.Contains(norm, "http") {
		return StateHeader, "", false
	}

	switch {
	case isTranscriptHeading(lower):
		return StateTranscript, "", true
	case isTodoHeading(lower):
		return StateChaptersAndTodos, "todos", true
	case isChapterHeading(lower):
		return StateChaptersAndTodos, "chapters", true
	case isSpeakerSummaryHeading(lower):
		return StateAISummary, "speaker_summaries", true
	case isAISummaryHeading(lower):
		return StateAISummary, "overview", true
	default:
		_ = isExplicitHeading
		return StateHeader, "", false
	}
}

func isAISummaryHeading(lower string) bool {
	switch lower {
	case "智能总结", "ai总结", "ai 总结", "ai纪要", "ai 纪要", "ai智能纪要", "智能纪要",
		"全文概要", "会议纪要", "会议总结", "内容总结", "摘要", "纪要",
		"ai summary", "summary", "meeting summary", "overview", "ai minutes":
		return true
	}
	return false
}

func isSpeakerSummaryHeading(lower string) bool {
	switch lower {
	case "发言人总结", "发言总结", "发言人观点", "核心观点", "speaker summaries", "speaker summary":
		return true
	}
	return false
}

func isChapterHeading(lower string) bool {
	switch lower {
	case "智能章节", "章节速览", "章节", "议题章节", "议程章节", "章节与待办", "chapters", "meeting chapters", "topics":
		return true
	}
	return false
}

func isTodoHeading(lower string) bool {
	switch lower {
	case "待办事项", "待办", "会议待办", "行动项", "后续行动", "待办任务", "action items", "todos", "todo", "tasks":
		return true
	}
	return false
}

func isTranscriptHeading(lower string) bool {
	switch lower {
	case "文字记录", "会议转写", "语音转写", "转写记录", "逐字稿", "发言记录", "会议实录", "对话记录",
		"transcript", "full transcript", "meeting transcript", "speech transcript":
		return true
	}
	return false
}

func parseHeaderLine(line string, p *normalizer.CanonicalMeetingPayload) {
	if m := reHeaderKV.FindStringSubmatch(line); len(m) == 3 {
		key := strings.ToLower(strings.TrimSpace(m[1]))
		val := strings.TrimSpace(normalizer.SanitizeUntrustedText(m[2]))
		if val == "" {
			return
		}
		switch {
		case strings.Contains(key, "主题") || strings.Contains(key, "标题") || strings.Contains(key, "名称") ||
			strings.Contains(key, "topic") || strings.Contains(key, "title"):
			p.Title = val
		case strings.Contains(key, "会议号") || strings.Contains(key, "会议id") ||
			strings.Contains(key, "meeting id") || strings.Contains(key, "meeting code"):
			p.ExternalIDs.MeetingCode = normalizer.NormalizeMeetingCode(val)
		case strings.Contains(key, "录制id") || strings.Contains(key, "record"):
			p.ExternalIDs.RecordFileID = val
		case strings.Contains(key, "分享") || strings.Contains(key, "share"):
			if sm := reShareURLID.FindStringSubmatch(val); len(sm) == 2 {
				p.ExternalIDs.SharingID = sm[1]
			}
			p.MediaRefs = append(p.MediaRefs, normalizer.MediaRef{
				Kind: "playback_url",
				Name: "Tencent Meeting Share",
				URI:  val,
			})
		case strings.Contains(key, "时长") || strings.Contains(key, "duration"):
			if ms := parseDurationTextMS(val); ms > 0 {
				p.DurationMS = ms
			}
		case strings.Contains(key, "时间") || strings.Contains(key, "date") || strings.Contains(key, "time"):
			if start, end, ok := parseMeetingTimeRange(val); ok {
				p.StartedAt = start
				if !end.IsZero() && end.After(start) {
					e := end
					p.EndedAt = &e
					if p.DurationMS <= 0 {
						p.DurationMS = end.Sub(start).Milliseconds()
					}
				}
			}
		case strings.Contains(key, "参会") || strings.Contains(key, "与会") || strings.Contains(key, "participant") || strings.Contains(key, "attendee"):
			for _, name := range splitListItems(val) {
				p.Participants = append(p.Participants, normalizer.Participant{Name: name, Role: "attendee"})
			}
		case strings.Contains(key, "主持") || strings.Contains(key, "host"):
			for _, name := range splitListItems(val) {
				p.Participants = append(p.Participants, normalizer.Participant{Name: name, Role: "host"})
			}
		}
		return
	}

	// First plain line in Header becomes Title if not set yet.
	if p.Title == "" {
		p.Title = strings.TrimSpace(strings.TrimLeft(line, "# "))
	}
}

func handleDocxTable(rows [][]string, state ParserState, p *normalizer.CanonicalMeetingPayload, ensureAISummary func() *normalizer.AISummary) {
	if len(rows) == 0 {
		return
	}
	// Sanitize every cell first.
	cleanRows := make([][]string, 0, len(rows))
	for _, r := range rows {
		cr := make([]string, len(r))
		nonEmpty := false
		for i, cell := range r {
			cr[i] = strings.TrimSpace(normalizer.SanitizeUntrustedText(cell))
			if cr[i] != "" {
				nonEmpty = true
			}
		}
		if nonEmpty {
			cleanRows = append(cleanRows, cr)
		}
	}
	if len(cleanRows) == 0 {
		return
	}

	// Detect if first row is a Todo/ActionItem table header.
	titleIdx, assigneeIdx, dueIdx, statusIdx, isTodoHeader := matchTodoTableHeader(cleanRows[0])
	if isTodoHeader {
		sum := ensureAISummary()
		for _, r := range cleanRows[1:] {
			item := normalizer.ActionItem{
				Title:    cellAt(r, titleIdx),
				Assignee: cellAt(r, assigneeIdx),
				DueDate:  cellAt(r, dueIdx),
				Status:   cellAt(r, statusIdx),
			}
			if item.Title != "" {
				sum.ActionItems = append(sum.ActionItems, item)
			}
		}
		return
	}

	// In Header state, 2-column key-value tables carry meeting metadata.
	if state == StateHeader && len(cleanRows[0]) == 2 {
		for _, r := range cleanRows {
			if len(r) >= 2 && r[0] != "" && r[1] != "" {
				parseHeaderLine(r[0]+"："+r[1], p)
			}
		}
		return
	}

	// In ChaptersAndTodos / AISummary state, treat unlabeled multi-column tables as ActionItems.
	if state == StateChaptersAndTodos || state == StateAISummary {
		sum := ensureAISummary()
		for _, r := range cleanRows {
			item := normalizer.ActionItem{
				Title:    cellAt(r, 0),
				Assignee: cellAt(r, 1),
				DueDate:  cellAt(r, 2),
				Status:   cellAt(r, 3),
			}
			if item.Title != "" {
				sum.ActionItems = append(sum.ActionItems, item)
			}
		}
		return
	}

	// In Transcript state, support 3-column [Time, Speaker, Text] tables.
	if state == StateTranscript && len(cleanRows[0]) >= 2 {
		startRow := 0
		firstCell := strings.ToLower(cleanRows[0][0])
		if strings.Contains(firstCell, "时间") || strings.Contains(firstCell, "time") || strings.Contains(firstCell, "发言") {
			startRow = 1
		}
		for _, r := range cleanRows[startRow:] {
			if len(r) >= 3 {
				if ts, ok := parseTimestampMS(r[0]); ok {
					p.Segments = append(p.Segments, normalizer.TranscriptSeg{
						StartMS:     ts,
						EndMS:       ts,
						SpeakerName: r[1],
						Text:        r[2],
					})
					continue
				}
			}
			if len(r) == 2 && r[1] != "" {
				p.Segments = append(p.Segments, normalizer.TranscriptSeg{
					SpeakerName: r[0],
					Text:        r[1],
				})
			}
		}
	}
}

func matchTodoTableHeader(header []string) (titleIdx, assigneeIdx, dueIdx, statusIdx int, ok bool) {
	titleIdx, assigneeIdx, dueIdx, statusIdx = -1, -1, -1, -1
	hits := 0
	for i, raw := range header {
		h := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case strings.Contains(h, "待办") || strings.Contains(h, "事项") || strings.Contains(h, "任务") ||
			strings.Contains(h, "内容") || strings.Contains(h, "行动") || strings.Contains(h, "task") ||
			strings.Contains(h, "action") || strings.Contains(h, "todo") || strings.Contains(h, "item"):
			if titleIdx < 0 {
				titleIdx = i
				hits++
			}
		case strings.Contains(h, "负责") || strings.Contains(h, "责任") || strings.Contains(h, "指派") ||
			strings.Contains(h, "跟进") || strings.Contains(h, "assignee") || strings.Contains(h, "owner"):
			if assigneeIdx < 0 {
				assigneeIdx = i
				hits++
			}
		case strings.Contains(h, "截止") || strings.Contains(h, "日期") || strings.Contains(h, "时间") ||
			strings.Contains(h, "期限") || strings.Contains(h, "due") || strings.Contains(h, "deadline"):
			if dueIdx < 0 {
				dueIdx = i
				hits++
			}
		case strings.Contains(h, "状态") || strings.Contains(h, "进度") || strings.Contains(h, "status"):
			if statusIdx < 0 {
				statusIdx = i
				hits++
			}
		}
	}
	if titleIdx >= 0 && hits >= 2 {
		return titleIdx, assigneeIdx, dueIdx, statusIdx, true
	}
	return -1, -1, -1, -1, false
}

func cellAt(row []string, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return row[idx]
}

// --- Transcript Line Parsers & Anti-False-Positive Speaker Splitting ---

// tryParseSpeakerTimestampHeader parses Variant 2 headers: "张三 00:01:23" or "张三 2026-04-01 00:01:23".
func tryParseSpeakerTimestampHeader(line string) (speaker string, startMS int64, ok bool) {
	if m := reSpeakerThenDate.FindStringSubmatch(line); len(m) == 3 {
		sp := strings.TrimSpace(m[1])
		if ts, valid := parseTimestampMS(m[2]); valid && isLikelySpeakerName(sp) {
			return sp, ts, true
		}
	}
	if m := reSpeakerThenTS.FindStringSubmatch(line); len(m) == 3 {
		sp := strings.TrimSpace(m[1])
		if ts, valid := parseTimestampMS(m[2]); valid && isLikelySpeakerName(sp) {
			return sp, ts, true
		}
	}
	return "", 0, false
}

// tryParseTimestampedLine parses Variants 1, 3, and 4:
//   - Variant 1: "[00:01:23] 张三：你好" or "[00:01:23] 纯文本"
//   - Variant 3: "00:01:23 张三: 你好"
//   - Variant 4: "00:01:23 纯文本内容"
func tryParseTimestampedLine(line string) (startMS int64, speaker string, text string, ok bool) {
	var tsStr, rest string
	if m := reBracketedTSLine.FindStringSubmatch(line); len(m) == 3 {
		tsStr, rest = m[1], strings.TrimSpace(m[2])
	} else if m := reLeadingTSLine.FindStringSubmatch(line); len(m) == 3 {
		tsStr, rest = m[1], strings.TrimSpace(m[2])
	} else {
		return 0, "", "", false
	}

	ts, valid := parseTimestampMS(tsStr)
	if !valid || rest == "" {
		return 0, "", "", false
	}

	if sp, body, hasSpeaker := splitSafeSpeakerColon(rest); hasSpeaker {
		return ts, sp, body, true
	}
	return ts, "Speaker", rest, true
}

// splitSafeSpeakerColon splits "<Speaker>：<Body>" or "<Speaker>: <Body>" ONLY when the prefix
// passes strict speaker-name checks so normal body sentences with colons (e.g. "注意：...",
// "原因如下：...", "见 https://a.b:8443/v1", "14:30 开始") are never falsely split.
func splitSafeSpeakerColon(line string) (speaker string, body string, ok bool) {
	colonIdx := -1
	colonLen := 0
	for i, r := range line {
		if r == '：' || r == ':' {
			colonIdx = i
			colonLen = utf8.RuneLen(r)
			break
		}
	}
	if colonIdx <= 0 {
		return "", "", false
	}

	prefix := strings.TrimSpace(line[:colonIdx])
	rest := strings.TrimSpace(line[colonIdx+colonLen:])
	if prefix == "" || rest == "" {
		return "", "", false
	}

	// Never split URL schemes like "https://..." or "http://..." or "fdb://...".
	if strings.HasPrefix(rest, "//") {
		return "", "", false
	}
	// Never split time-of-day or numeric ratios like "14:30" or "3:1".
	if line[colonIdx] == ':' && colonIdx+1 < len(line) && isASCIIDigit(line[colonIdx-1]) && isASCIIDigit(line[colonIdx+1]) {
		return "", "", false
	}

	if !isLikelySpeakerName(prefix) {
		return "", "", false
	}
	return prefix, rest, true
}

// isLikelySpeakerName strictly validates whether a candidate token is a speaker name rather than
// a prose lead-in, sentence fragment, URL, or numbered item.
func isLikelySpeakerName(candidate string) bool {
	s := strings.TrimSpace(candidate)
	if s == "" {
		return false
	}
	runes := []rune(s)
	if len(runes) < 1 || len(runes) > 20 {
		return false
	}
	// Block prose lead-in keywords (Chinese & English).
	if _, blocked := proseLeadIns[strings.ToLower(s)]; blocked {
		return false
	}
	// Block URLs, bullets, numbered lists, or JSON keys.
	if reURLScheme.MatchString(s) || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "•") || strings.HasPrefix(s, "*") {
		return false
	}
	if strings.HasPrefix(s, `"`) || strings.HasPrefix(s, `'`) || strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
		return false
	}

	// Reject pure numbers or timestamp fragments.
	allDigitsOrPunct := true
	spaceCount := 0
	for _, r := range runes {
		if unicode.IsLetter(r) {
			allDigitsOrPunct = false
		}
		if r == ' ' || r == '\t' {
			spaceCount++
			continue
		}
		// Sentence punctuation inside a speaker name is a strong false-positive signal.
		switch r {
		case '，', '。', '！', '？', '；', '、', ',', '!', '?', ';', '/', '\\', '=', '<', '>', '"', '\'':
			return false
		}
	}
	if allDigitsOrPunct {
		return false
	}
	// More than 2 internal spaces usually means a phrase/sentence, not a speaker name.
	if spaceCount > 2 {
		return false
	}
	return true
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// --- Chapters & Action Items ---

func parseChapterLine(line string) (normalizer.Chapter, bool) {
	if m := reChapterWithTS.FindStringSubmatch(line); len(m) == 3 {
		if ts, ok := parseTimestampMS(m[1]); ok {
			title, summary := splitTitleAndSummary(m[2])
			if title != "" {
				return normalizer.Chapter{
					Title:   title,
					StartMS: ts,
					Summary: summary,
				}, true
			}
		}
	}
	if m := reChapterTrailTS.FindStringSubmatch(line); len(m) >= 3 {
		if startMS, ok := parseTimestampMS(m[2]); ok {
			var endMS int64
			if len(m) >= 4 && m[3] != "" {
				if e, eok := parseTimestampMS(m[3]); eok {
					endMS = e
				}
			}
			title, summary := splitTitleAndSummary(m[1])
			if title != "" {
				return normalizer.Chapter{
					Title:   title,
					StartMS: startMS,
					EndMS:   endMS,
					Summary: summary,
				}, true
			}
		}
	}
	return normalizer.Chapter{}, false
}

func splitTitleAndSummary(s string) (string, string) {
	s = strings.TrimSpace(s)
	for _, sep := range []string{"：", ": ", " - ", " — "} {
		if idx := strings.Index(s, sep); idx > 0 {
			left := strings.TrimSpace(s[:idx])
			right := strings.TrimSpace(s[idx+len(sep):])
			if left != "" && right != "" && !strings.HasPrefix(right, "//") {
				return left, right
			}
		}
	}
	return s, ""
}

func parseActionItemLine(line string) (normalizer.ActionItem, bool) {
	m := reTodoBullet.FindStringSubmatch(line)
	body := line
	if len(m) == 2 {
		body = strings.TrimSpace(m[1])
	} else if !strings.Contains(line, "|") && !reInlineAssignee.MatchString(line) && !reInlineDue.MatchString(line) {
		return normalizer.ActionItem{}, false
	}
	if body == "" {
		return normalizer.ActionItem{}, false
	}

	status := ""
	if strings.Contains(line, "[x]") || strings.Contains(line, "[X]") {
		status = "done"
	} else if strings.Contains(line, "[ ]") {
		status = "open"
	}

	// Pipe-delimited fallback: "任务标题 | 负责人 | 截止日期 | 状态"
	if strings.Contains(body, "|") {
		parts := strings.Split(body, "|")
		item := normalizer.ActionItem{
			Title:  strings.TrimSpace(parts[0]),
			Status: status,
		}
		if len(parts) > 1 {
			item.Assignee = strings.TrimSpace(parts[1])
		}
		if len(parts) > 2 {
			item.DueDate = strings.TrimSpace(parts[2])
		}
		if len(parts) > 3 && strings.TrimSpace(parts[3]) != "" {
			item.Status = strings.TrimSpace(parts[3])
		}
		if item.Title != "" {
			return item, true
		}
	}

	item := normalizer.ActionItem{Status: status}
	if am := reInlineAssignee.FindStringSubmatch(body); len(am) == 2 {
		item.Assignee = strings.TrimSpace(am[1])
	}
	if dm := reInlineDue.FindStringSubmatch(body); len(dm) == 2 {
		item.DueDate = strings.TrimSpace(dm[1])
	}
	if sm := reInlineStatus.FindStringSubmatch(body); len(sm) == 2 {
		item.Status = strings.TrimSpace(sm[1])
	}

	// Strip trailing parenthetical metadata from title if present.
	title := body
	for _, openParen := range []string{"（", "("} {
		if idx := strings.Index(title, openParen); idx > 0 {
			tail := title[idx:]
			if reInlineAssignee.MatchString(tail) || reInlineDue.MatchString(tail) || reInlineStatus.MatchString(tail) {
				title = strings.TrimSpace(title[:idx])
				break
			}
		}
	}
	item.Title = strings.TrimSpace(title)
	if item.Title == "" {
		return normalizer.ActionItem{}, false
	}
	return item, true
}

// --- Subtitle Parsers (.srt / .vtt) ---

func parseSRT(raw string) (*normalizer.CanonicalMeetingPayload, error) {
	clean := strings.TrimPrefix(normalizer.SanitizeUntrustedText(raw), "\uFEFF")
	blocks := regexp.MustCompile(`\n\s*\n`).Split(clean, -1)

	p := &normalizer.CanonicalMeetingPayload{
		SchemaVersion: normalizer.SchemaVersionV1,
		SourceChannel: normalizer.ChannelFileImport,
		QualityRank:   normalizer.QualityDocxOrSubtitle,
		Segments:      []normalizer.TranscriptSeg{},
	}

	for _, blk := range blocks {
		lines := nonEmptyLines(blk)
		if len(lines) == 0 {
			continue
		}
		timeIdx := -1
		var startMS, endMS int64
		for i, l := range lines {
			if m := reSubtitleRange.FindStringSubmatch(l); len(m) == 3 {
				s, ok1 := parseTimestampMS(m[1])
				e, ok2 := parseTimestampMS(m[2])
				if ok1 && ok2 {
					timeIdx = i
					startMS, endMS = s, e
					break
				}
			}
		}
		if timeIdx < 0 || timeIdx+1 >= len(lines) {
			continue
		}
		cueText := strings.TrimSpace(reHTMLTag.ReplaceAllString(strings.Join(lines[timeIdx+1:], "\n"), ""))
		if cueText == "" {
			continue
		}
		sp := "Speaker"
		body := cueText
		if s, b, ok := splitSafeSpeakerColon(cueText); ok {
			sp, body = s, b
		}
		p.Segments = append(p.Segments, normalizer.TranscriptSeg{
			SpeakerName: sp,
			StartMS:     startMS,
			EndMS:       endMS,
			Text:        body,
		})
	}
	return p, nil
}

func parseVTT(raw string) (*normalizer.CanonicalMeetingPayload, error) {
	clean := strings.TrimPrefix(normalizer.SanitizeUntrustedText(raw), "\uFEFF")
	blocks := regexp.MustCompile(`\n\s*\n`).Split(clean, -1)

	p := &normalizer.CanonicalMeetingPayload{
		SchemaVersion: normalizer.SchemaVersionV1,
		SourceChannel: normalizer.ChannelFileImport,
		QualityRank:   normalizer.QualityDocxOrSubtitle,
		Segments:      []normalizer.TranscriptSeg{},
	}

	for _, blk := range blocks {
		lines := nonEmptyLines(blk)
		if len(lines) == 0 {
			continue
		}
		firstUpper := strings.ToUpper(strings.TrimSpace(lines[0]))
		if strings.HasPrefix(firstUpper, "WEBVTT") ||
			strings.HasPrefix(firstUpper, "NOTE") ||
			strings.HasPrefix(firstUpper, "STYLE") ||
			strings.HasPrefix(firstUpper, "REGION") {
			continue
		}

		timeIdx := -1
		var startMS, endMS int64
		for i, l := range lines {
			if m := reSubtitleRange.FindStringSubmatch(l); len(m) == 3 {
				s, ok1 := parseTimestampMS(m[1])
				e, ok2 := parseTimestampMS(m[2])
				if ok1 && ok2 {
					timeIdx = i
					startMS, endMS = s, e
					break
				}
			}
		}
		if timeIdx < 0 || timeIdx+1 >= len(lines) {
			continue
		}

		rawCue := strings.TrimSpace(strings.Join(lines[timeIdx+1:], "\n"))
		sp := "Speaker"
		body := rawCue

		if vm := reVTTVoiceTag.FindStringSubmatch(rawCue); len(vm) == 3 {
			sp = strings.TrimSpace(vm[1])
			body = strings.TrimSpace(reHTMLTag.ReplaceAllString(vm[2], ""))
		} else {
			body = strings.TrimSpace(reHTMLTag.ReplaceAllString(rawCue, ""))
			if s, b, ok := splitSafeSpeakerColon(body); ok {
				sp, body = s, b
			}
		}
		if body == "" {
			continue
		}
		p.Segments = append(p.Segments, normalizer.TranscriptSeg{
			SpeakerName: sp,
			StartMS:     startMS,
			EndMS:       endMS,
			Text:        body,
		})
	}
	return p, nil
}

// --- Pure-Go DOCX Extractor (archive/zip + encoding/xml, paragraphs AND tables) ---

func extractDocxBlocks(raw []byte) ([]docBlock, error) {
	if int64(len(raw)) > docxMaxArchiveBytes {
		return nil, fmt.Errorf("docx archive exceeds max allowed size (%d bytes)", docxMaxArchiveBytes)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("invalid docx zip archive: %w", err)
	}
	if len(zr.File) > docxMaxEntries {
		return nil, fmt.Errorf("docx zip entry count %d exceeds limit %d", len(zr.File), docxMaxEntries)
	}

	var docXML []byte
	var totalUncompressed int64
	for _, f := range zr.File {
		cleanName := strings.TrimPrefix(filepath.ToSlash(f.Name), "/")
		if strings.Contains(cleanName, "..") {
			return nil, errors.New("docx archive contains unsafe path traversal entry")
		}
		rc, oerr := f.Open()
		if oerr != nil {
			return nil, fmt.Errorf("failed to open docx entry %q: %w", f.Name, oerr)
		}
		limited := io.LimitReader(rc, docxMaxEntryBytes+1)
		data, rerr := io.ReadAll(limited)
		_ = rc.Close()
		if rerr != nil {
			return nil, fmt.Errorf("failed to read docx entry %q: %w", f.Name, rerr)
		}
		if int64(len(data)) > docxMaxEntryBytes {
			return nil, fmt.Errorf("docx entry %q exceeds max entry size", f.Name)
		}
		totalUncompressed += int64(len(data))
		if totalUncompressed > docxMaxUncompressedBytes {
			return nil, errors.New("docx uncompressed size exceeds zip-bomb limit")
		}
		if int64(len(data)) >= docxMinRatioCheckBytes && f.CompressedSize64 > 0 {
			ratio := float64(len(data)) / float64(f.CompressedSize64)
			if ratio > docxMaxCompressionRatio {
				return nil, fmt.Errorf("docx entry %q exceeds compression ratio limit", f.Name)
			}
		}
		if cleanName == "word/document.xml" {
			docXML = data
		}
	}
	if len(docXML) == 0 {
		return nil, errors.New("docx archive missing word/document.xml")
	}
	if bytes.Contains(bytes.ToUpper(docXML), []byte("<!DOCTYPE")) || bytes.Contains(bytes.ToUpper(docXML), []byte("<!ENTITY")) {
		return nil, errors.New("docx xml contains forbidden DTD/ENTITY declaration")
	}

	return parseWordDocumentXML(docXML)
}

func parseWordDocumentXML(docXML []byte) ([]docBlock, error) {
	dec := xml.NewDecoder(bytes.NewReader(docXML))
	dec.Strict = false

	var blocks []docBlock
	inBody := false

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse word/document.xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "body" {
				inBody = true
				continue
			}
			if !inBody {
				continue
			}
			switch t.Name.Local {
			case "p":
				text, isHeading, perr := readWordParagraph(dec)
				if perr != nil {
					return nil, perr
				}
				if strings.TrimSpace(text) != "" {
					blocks = append(blocks, docBlock{
						Text:      text,
						IsHeading: isHeading,
					})
				}
			case "tbl":
				rows, terr := readWordTable(dec)
				if terr != nil {
					return nil, terr
				}
				if len(rows) > 0 {
					blocks = append(blocks, docBlock{
						IsTable: true,
						Rows:    rows,
					})
				}
			}
		case xml.EndElement:
			if t.Name.Local == "body" {
				inBody = false
			}
		}
	}
	return blocks, nil
}

func readWordParagraph(dec *xml.Decoder) (string, bool, error) {
	var b strings.Builder
	isHeading := false
	depth := 1
	inText := false

	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			return "", false, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			switch t.Name.Local {
			case "t", "instrText":
				if t.Name.Local == "t" {
					inText = true
				}
			case "tab":
				b.WriteByte('\t')
			case "br", "cr":
				b.WriteByte('\n')
			case "pStyle":
				for _, attr := range t.Attr {
					if attr.Name.Local == "val" {
						v := strings.ToLower(attr.Value)
						if strings.Contains(v, "heading") || strings.Contains(v, "title") || v == "1" || v == "2" || v == "3" {
							isHeading = true
						}
					}
				}
			}
		case xml.CharData:
			if inText {
				b.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == "t" {
				inText = false
			}
			depth--
		}
	}
	return b.String(), isHeading, nil
}

func readWordTable(dec *xml.Decoder) ([][]string, error) {
	var rows [][]string
	depth := 1

	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if t.Name.Local == "tr" {
				row, rerr := readWordTableRow(dec)
				if rerr != nil {
					return nil, rerr
				}
				// readWordTableRow consumed matching </tr >, so decrement depth back.
				depth--
				if len(row) > 0 {
					rows = append(rows, row)
				}
			}
		case xml.EndElement:
			depth--
		}
	}
	return rows, nil
}

func readWordTableRow(dec *xml.Decoder) ([]string, error) {
	var cells []string
	depth := 1

	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if t.Name.Local == "tc" {
				cellText, cerr := readWordTableCell(dec)
				if cerr != nil {
					return nil, cerr
				}
				depth--
				cells = append(cells, cellText)
			}
		case xml.EndElement:
			depth--
		}
	}
	return cells, nil
}

func readWordTableCell(dec *xml.Decoder) (string, error) {
	var parts []string
	depth := 1

	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if t.Name.Local == "p" {
				txt, _, perr := readWordParagraph(dec)
				if perr != nil {
					return "", perr
				}
				depth--
				if trimmed := strings.TrimSpace(txt); trimmed != "" {
					parts = append(parts, trimmed)
				}
			}
		case xml.EndElement:
			depth--
		}
	}
	return strings.Join(parts, "\n"), nil
}

// --- Pure-Go PDF Text Extractor (stream/FlateDecode + BT..ET + fallback) ---

func extractPDFText(raw []byte) (string, error) {
	if !bytes.Contains(raw[:min(len(raw), 1024)], []byte("%PDF-")) {
		return "", errors.New("invalid pdf header")
	}

	var extracted []string
	var decompressedFallback []string

	matches := rePDFStreamBlock.FindAllSubmatch(raw, -1)
	for _, m := range matches {
		streamData := m[1]
		content := streamData
		// Try zlib/FlateDecode decompression first; fall back to raw stream bytes.
		if zr, err := zlib.NewReader(bytes.NewReader(streamData)); err == nil {
			if out, rerr := io.ReadAll(io.LimitReader(zr, 16<<20)); rerr == nil && len(out) > 0 {
				content = out
			}
			_ = zr.Close()
		}
		if txt := extractPDFBTETText(content); strings.TrimSpace(txt) != "" {
			extracted = append(extracted, txt)
		} else if fb := extractPrintableTextFallback(content); strings.TrimSpace(fb) != "" {
			decompressedFallback = append(decompressedFallback, fb)
		}
	}

	// Also check top-level BT..ET outside stream blocks (minimal synthetic PDFs).
	if len(extracted) == 0 {
		if txt := extractPDFBTETText(raw); strings.TrimSpace(txt) != "" {
			extracted = append(extracted, txt)
		}
	}
	if len(extracted) > 0 {
		return strings.Join(extracted, "\n"), nil
	}
	if len(decompressedFallback) > 0 {
		return strings.Join(decompressedFallback, "\n"), nil
	}
	if fb := extractPrintableTextFallback(raw); strings.TrimSpace(fb) != "" {
		return fb, nil
	}
	return "", errors.New("no extractable text found in pdf")
}

func extractPDFBTETText(content []byte) string {
	blocks := rePDFBTETBlock.FindAllSubmatch(content, -1)
	if len(blocks) == 0 {
		return ""
	}
	var out strings.Builder
	for _, b := range blocks {
		text := parsePDFTextBlock(b[1])
		if strings.TrimSpace(text) != "" {
			if out.Len() > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(strings.TrimSpace(text))
		}
	}
	return out.String()
}

func parsePDFTextBlock(block []byte) string {
	var out strings.Builder
	var pendingStrings []string
	i := 0
	n := len(block)

	for i < n {
		c := block[i]
		// Skip whitespace
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' {
			i++
			continue
		}
		// PDF comment
		if c == '%' {
			for i < n && block[i] != '\n' && block[i] != '\r' {
				i++
			}
			continue
		}
		// Literal string (...)
		if c == '(' {
			s, next := readPDFLiteralString(block, i)
			pendingStrings = append(pendingStrings, s)
			i = next
			continue
		}
		// Hex string <...> (not dictionary <<...>>)
		if c == '<' && i+1 < n && block[i+1] != '<' {
			s, next := readPDFHexString(block, i)
			pendingStrings = append(pendingStrings, s)
			i = next
			continue
		}
		// Array [...] for TJ
		if c == '[' {
			s, next := readPDFTextArray(block, i)
			pendingStrings = append(pendingStrings, s)
			i = next
			continue
		}
		// Operator or number token
		start := i
		for i < n && !isPDFDelimiter(block[i]) {
			i++
		}
		if i == start {
			i++
			continue
		}
		tok := string(block[start:i])
		switch tok {
		case "Tj", "TJ":
			if len(pendingStrings) > 0 {
				out.WriteString(strings.Join(pendingStrings, ""))
				pendingStrings = pendingStrings[:0]
			}
		case "'", `"`:
			if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
				out.WriteByte('\n')
			}
			if len(pendingStrings) > 0 {
				out.WriteString(strings.Join(pendingStrings, ""))
				pendingStrings = pendingStrings[:0]
			}
		case "T*", "Td", "TD", "Tm":
			if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
				out.WriteByte('\n')
			}
		}
	}
	return out.String()
}

func isPDFDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\f', '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	}
	return false
}

func readPDFLiteralString(buf []byte, start int) (string, int) {
	i := start + 1
	depth := 1
	var raw []byte

	for i < len(buf) && depth > 0 {
		b := buf[i]
		if b == '\\' && i+1 < len(buf) {
			i++
			esc := buf[i]
			switch esc {
			case 'n':
				raw = append(raw, '\n')
			case 'r':
				raw = append(raw, '\r')
			case 't':
				raw = append(raw, '\t')
			case 'b':
				raw = append(raw, '\b')
			case 'f':
				raw = append(raw, '\f')
			case '(', ')', '\\':
				raw = append(raw, esc)
			case '\r':
				if i+1 < len(buf) && buf[i+1] == '\n' {
					i++
				}
			case '\n':
				// line continuation
			default:
				if esc >= '0' && esc <= '7' {
					oct := []byte{esc}
					for k := 0; k < 2 && i+1 < len(buf) && buf[i+1] >= '0' && buf[i+1] <= '7'; k++ {
						i++
						oct = append(oct, buf[i])
					}
					if v, err := strconv.ParseUint(string(oct), 8, 8); err == nil {
						raw = append(raw, byte(v))
					}
				} else {
					raw = append(raw, esc)
				}
			}
			i++
			continue
		}
		if b == '(' {
			depth++
			raw = append(raw, b)
		} else if b == ')' {
			depth--
			if depth > 0 {
				raw = append(raw, b)
			}
		} else {
			raw = append(raw, b)
		}
		i++
	}
	return decodePDFStringBytes(raw), i
}

func readPDFHexString(buf []byte, start int) (string, int) {
	i := start + 1
	var hexChars []byte
	for i < len(buf) && buf[i] != '>' {
		b := buf[i]
		if (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F') {
			hexChars = append(hexChars, b)
		}
		i++
	}
	if i < len(buf) && buf[i] == '>' {
		i++
	}
	if len(hexChars)%2 == 1 {
		hexChars = append(hexChars, '0')
	}
	decoded, err := hex.DecodeString(string(hexChars))
	if err != nil {
		return "", i
	}
	return decodePDFStringBytes(decoded), i
}

func readPDFTextArray(buf []byte, start int) (string, int) {
	i := start + 1
	var b strings.Builder
	for i < len(buf) && buf[i] != ']' {
		switch buf[i] {
		case '(':
			s, next := readPDFLiteralString(buf, i)
			b.WriteString(s)
			i = next
		case '<':
			if i+1 < len(buf) && buf[i+1] != '<' {
				s, next := readPDFHexString(buf, i)
				b.WriteString(s)
				i = next
			} else {
				i++
			}
		default:
			i++
		}
	}
	if i < len(buf) && buf[i] == ']' {
		i++
	}
	return b.String(), i
}

func decodePDFStringBytes(raw []byte) string {
	if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
		return decodeUTF16BE(raw[2:])
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	// If even-length and contains high bytes (common for CID/UTF-16BE without BOM), decode UTF-16BE.
	if len(raw) >= 2 && len(raw)%2 == 0 {
		return decodeUTF16BE(raw)
	}
	// Fallback Latin-1 decode.
	var b strings.Builder
	for _, c := range raw {
		b.WriteRune(rune(c))
	}
	return b.String()
}

func decodeUTF16BE(raw []byte) string {
	n := len(raw) / 2
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = uint16(raw[2*i])<<8 | uint16(raw[2*i+1])
	}
	return string(utf16.Decode(u16))
}

func extractPrintableTextFallback(raw []byte) string {
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !utf8.ValidString(trimmed) {
			continue
		}
		if strings.HasPrefix(trimmed, "%PDF") || strings.HasPrefix(trimmed, "xref") ||
			strings.HasPrefix(trimmed, "trailer") || strings.HasPrefix(trimmed, "startxref") ||
			strings.HasPrefix(trimmed, "%%EOF") || strings.HasSuffix(trimmed, " obj") ||
			trimmed == "endobj" || trimmed == "stream" || trimmed == "endstream" ||
			strings.HasPrefix(trimmed, "<<") {
			continue
		}
		printable := 0
		total := 0
		for _, r := range trimmed {
			total++
			if unicode.IsPrint(r) {
				printable++
			}
		}
		if total >= 4 && printable*10 >= total*9 {
			lines = append(lines, trimmed)
		}
	}
	return strings.Join(lines, "\n")
}

// --- Timestamp & Date Helpers ---

// parseTimestampMS parses "HH:MM:SS(.mmm|,mmm)" or "MM:SS(.mmm|,mmm)" into milliseconds.
func parseTimestampMS(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	var fracMS int64
	if idx := strings.IndexAny(s, ".,"); idx >= 0 {
		fracStr := s[idx+1:]
		s = s[:idx]
		if len(fracStr) > 3 {
			fracStr = fracStr[:3]
		}
		for len(fracStr) < 3 {
			fracStr += "0"
		}
		v, err := strconv.ParseInt(fracStr, 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		fracMS = v
	}

	parts := strings.Split(s, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return 0, false
	}
	nums := make([]int64, len(parts))
	for i, part := range parts {
		v, err := strconv.ParseInt(part, 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		nums[i] = v
	}

	var totalSec int64
	if len(nums) == 3 {
		if nums[1] >= 60 || nums[2] >= 60 {
			return 0, false
		}
		totalSec = nums[0]*3600 + nums[1]*60 + nums[2]
	} else {
		if nums[1] >= 60 {
			return 0, false
		}
		totalSec = nums[0]*60 + nums[1]
	}
	return totalSec*1000 + fracMS, true
}

func parseDurationTextMS(s string) int64 {
	s = strings.TrimSpace(s)
	if ts, ok := parseTimestampMS(s); ok {
		return ts
	}
	if m := reDurationCN.FindStringSubmatch(s); len(m) == 4 && (m[1] != "" || m[2] != "" || m[3] != "") {
		h, _ := strconv.ParseInt(m[1], 10, 64)
		mi, _ := strconv.ParseInt(m[2], 10, 64)
		sec, _ := strconv.ParseInt(m[3], 10, 64)
		return (h*3600 + mi*60 + sec) * 1000
	}
	return 0
}

func parseMeetingTimeRange(s string) (time.Time, time.Time, bool) {
	s = strings.TrimSpace(s)
	// Handle ranges like "2026-04-01 10:00 - 11:00" or "2026-04-01 10:00:00 ~ 2026-04-01 11:00:00"
	var startPart, endPart string
	for _, sep := range []string{" ~ ", " - ", " 至 ", "~"} {
		if idx := strings.Index(s, sep); idx > 0 {
			startPart = strings.TrimSpace(s[:idx])
			endPart = strings.TrimSpace(s[idx+len(sep):])
			break
		}
	}
	if startPart == "" {
		startPart = s
	}

	start, ok := parseFlexibleTime(startPart)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	if endPart == "" {
		return start, time.Time{}, true
	}
	if end, eok := parseFlexibleTime(endPart); eok {
		return start, end, true
	}
	// If endPart is time-only like "11:00" or "11:00:00", attach start's date.
	datePrefix := start.Format("2006-01-02")
	if end, eok := parseFlexibleTime(datePrefix + " " + endPart); eok {
		return start, end, true
	}
	return start, time.Time{}, true
}

func parseFlexibleTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006/01/02 15:04:05",
		"2006/01/02 15:04",
		"2006年01月02日 15:04:05",
		"2006年01月02日 15:04",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func splitListItems(s string) []string {
	repl := strings.NewReplacer("、", ",", "，", ",", "；", ",", ";", ",")
	parts := strings.Split(repl.Replace(s), ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(normalizer.SanitizeUntrustedText(part)); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			out = append(out, t)
		}
	}
	return out
}
