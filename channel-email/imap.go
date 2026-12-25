package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// InboundAttachment mirrors the FDBase channel.inbound attachment envelope.
type InboundAttachment struct {
	FileName      string `json:"file_name,omitempty"`
	MimeType      string `json:"mime_type,omitempty"`
	ContentBase64 string `json:"content_base64,omitempty"`
	SizeBytes     int64  `json:"size_bytes,omitempty"`
}

// ParsedEmail is the structured result of parsing a raw RFC 5322 / MIME inbound email.
type ParsedEmail struct {
	UID         string
	MessageID   string
	InReplyTo   string
	ThreadKey   string
	FromAddress string
	FromName    string
	To          string
	Subject     string
	TextBody    string
	HTMLBody    string
	SentAt      time.Time
	Attachments []InboundAttachment
}

var reIMAPLiteral = regexp.MustCompile(`\{(\d+)\}\s*$`)

// PollIMAPUnseen connects to the configured IMAPS server, authenticates via XOAUTH2 or LOGIN,
// selects INBOX, searches UNSEEN UIDs, and fetches + parses each unseen RFC 5322 email.
func (p *Plugin) PollIMAPUnseen(ctx context.Context) ([]ParsedEmail, error) {
	if err := validateMailHost(p.cfg.IMAPHost, p.cfg.AllowCustomBase); err != nil {
		return nil, fmt.Errorf("channel-email: unsafe imap_host: %w", err)
	}
	addr := net.JoinHostPort(p.cfg.IMAPHost, strconv.Itoa(p.cfg.IMAPPort))
	dialFn := p.cfg.DialContext
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: 15 * time.Second}
		dialFn = safeDialContext(dialer, p.cfg.AllowCustomBase)
	}
	rawConn, err := dialFn(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("imap dial %s: %w", addr, err)
	}
	tlsConn := tls.Client(rawConn, p.effectiveTLSConfig(p.cfg.IMAPHost))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("imap TLS handshake: %w", err)
	}
	defer tlsConn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = tlsConn.SetDeadline(deadline)
	}

	br := bufio.NewReaderSize(tlsConn, 64*1024)
	bw := bufio.NewWriter(tlsConn)

	// Read server greeting (* OK ...).
	greeting, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(strings.TrimSpace(greeting), "* OK") {
		return nil, fmt.Errorf("imap unexpected greeting: %q (%v)", strings.TrimSpace(greeting), err)
	}

	tagSeq := 0
	sendCmd := func(cmd string) ([]string, [][]byte, error) {
		tagSeq++
		tag := fmt.Sprintf("A%04d", tagSeq)
		if _, err := fmt.Fprintf(bw, "%s %s\r\n", tag, cmd); err != nil {
			return nil, nil, err
		}
		if err := bw.Flush(); err != nil {
			return nil, nil, err
		}
		var lines []string
		var literals [][]byte
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return nil, nil, err
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if m := reIMAPLiteral.FindStringSubmatch(trimmed); len(m) == 2 {
				n, convErr := strconv.ParseInt(m[1], 10, 64)
				if convErr != nil || n < 0 || n > maxEmailRawBytes {
					return nil, nil, fmt.Errorf("imap invalid literal size %q", m[1])
				}
				lit := make([]byte, n)
				if _, err := io.ReadFull(br, lit); err != nil {
					return nil, nil, err
				}
				literals = append(literals, lit)
				lines = append(lines, trimmed)
				continue
			}
			if strings.HasPrefix(trimmed, tag+" ") {
				rest := strings.TrimPrefix(trimmed, tag+" ")
				if !strings.HasPrefix(strings.ToUpper(rest), "OK") {
					return lines, literals, fmt.Errorf("imap command failed: %s", scrubSecrets(rest, p.secrets()...))
				}
				return lines, literals, nil
			}
			lines = append(lines, trimmed)
		}
	}

	// Authenticate (XOAUTH2 or LOGIN).
	if p.isXOAUTH2() {
		if p.tokenSource == nil {
			return nil, fmt.Errorf("%w: token source not configured", ErrXOAUTH2AuthFailed)
		}
		tok, err := p.tokenSource.Token(ctx)
		if err != nil {
			return nil, err
		}
		xoauth := EncodeXOAUTH2InitialResponse(p.cfg.Username, tok)
		if _, _, err := sendCmd("AUTHENTICATE XOAUTH2 " + xoauth); err != nil {
			return nil, fmt.Errorf("%w: imap AUTHENTICATE XOAUTH2 failed: %v", ErrXOAUTH2AuthFailed, err)
		}
	} else {
		qUser, err := imapQuote(p.cfg.Username)
		if err != nil {
			return nil, fmt.Errorf("imap LOGIN invalid username: %w", err)
		}
		qPass, err := imapQuote(p.cfg.Password)
		if err != nil {
			return nil, fmt.Errorf("imap LOGIN invalid password: %w", err)
		}
		if _, _, err := sendCmd(fmt.Sprintf("LOGIN %s %s", qUser, qPass)); err != nil {
			return nil, fmt.Errorf("imap LOGIN failed: %w", err)
		}
	}

	if _, _, err := sendCmd("SELECT INBOX"); err != nil {
		return nil, fmt.Errorf("imap SELECT INBOX: %w", err)
	}

	searchLines, _, err := sendCmd("UID SEARCH UNSEEN")
	if err != nil {
		return nil, fmt.Errorf("imap UID SEARCH UNSEEN: %w", err)
	}
	var uids []string
	for _, line := range searchLines {
		if strings.HasPrefix(strings.ToUpper(line), "* SEARCH") {
			fields := strings.Fields(line)
			if len(fields) > 2 {
				uids = append(uids, fields[2:]...)
			}
		}
	}

	out := make([]ParsedEmail, 0, len(uids))
	for _, uid := range uids {
		if _, err := strconv.ParseUint(uid, 10, 64); err != nil {
			continue
		}
		_, literals, err := sendCmd(fmt.Sprintf("UID FETCH %s (BODY.PEEK[])", uid))
		if err != nil || len(literals) == 0 {
			continue
		}
		parsed, err := ParseRawEmail(literals[0])
		if err != nil {
			continue
		}
		parsed.UID = uid
		out = append(out, parsed)
	}
	_, _, _ = sendCmd("LOGOUT")
	return out, nil
}

func imapQuote(s string) (string, error) {
	if strings.ContainsAny(s, "\r\n\x00") {
		return "", errors.New("imap quoted string contains forbidden CR, LF, or NUL character")
	}
	esc := strings.ReplaceAll(s, `\`, `\\`)
	esc = strings.ReplaceAll(esc, `"`, `\"`)
	return `"` + esc + `"`, nil
}

// ParseRawEmail parses an RFC 5322 email (single-part or MIME multipart) into ParsedEmail.
func ParseRawEmail(raw []byte) (ParsedEmail, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ParsedEmail{}, fmt.Errorf("email: parse RFC5322 message: %w", err)
	}

	out := ParsedEmail{
		MessageID: strings.Trim(strings.TrimSpace(msg.Header.Get("Message-ID")), "<>"),
		InReplyTo: strings.Trim(strings.TrimSpace(msg.Header.Get("In-Reply-To")), "<>"),
		To:        strings.TrimSpace(msg.Header.Get("To")),
		Subject:   decodeMIMEHeader(msg.Header.Get("Subject")),
	}
	if fromRaw := strings.TrimSpace(msg.Header.Get("From")); fromRaw != "" {
		if addr, err := mail.ParseAddress(fromRaw); err == nil {
			out.FromAddress = addr.Address
			out.FromName = decodeMIMEHeader(addr.Name)
		} else {
			out.FromAddress = fromRaw
		}
	}
	if dateStr := strings.TrimSpace(msg.Header.Get("Date")); dateStr != "" {
		if t, err := mail.ParseDate(dateStr); err == nil {
			out.SentAt = t.UTC()
		}
	}
	if out.SentAt.IsZero() {
		out.SentAt = time.Now().UTC()
	}

	refs := strings.Fields(msg.Header.Get("References"))
	switch {
	case len(refs) > 0:
		out.ThreadKey = strings.Trim(refs[0], "<>")
	case out.InReplyTo != "":
		out.ThreadKey = out.InReplyTo
	case out.MessageID != "":
		out.ThreadKey = out.MessageID
	default:
		out.ThreadKey = out.FromAddress + ":" + out.Subject
	}

	contentType := msg.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/plain; charset=utf-8"
	}
	if err := parseMIMEBody(contentType, msg.Header.Get("Content-Transfer-Encoding"), msg.Body, &out); err != nil {
		return ParsedEmail{}, err
	}
	return out, nil
}

func parseMIMEBody(contentType, transferEncoding string, r io.Reader, out *ParsedEmail) error {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		data, readErr := readBoundedBody(r, maxEmailRawBytes)
		if readErr != nil {
			return readErr
		}
		out.TextBody = strings.TrimSpace(string(decodeTransferBytes(transferEncoding, data)))
		return nil
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return errors.New("email: multipart missing boundary")
		}
		mr := multipart.NewReader(r, boundary)
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("email: read multipart: %w", err)
			}
			partCT := part.Header.Get("Content-Type")
			if partCT == "" {
				partCT = "text/plain"
			}
			partEnc := part.Header.Get("Content-Transfer-Encoding")
			disp := part.Header.Get("Content-Disposition")
			fileName := part.FileName()
			if fileName != "" || strings.HasPrefix(strings.ToLower(disp), "attachment") {
				rawBytes, readErr := readBoundedBody(part, maxEmailRawBytes)
				_ = part.Close()
				if readErr != nil {
					return readErr
				}
				decoded := decodeTransferBytes(partEnc, rawBytes)
				if fileName == "" {
					fileName = "attachment.bin"
				}
				pMedia, _, _ := mime.ParseMediaType(partCT)
				out.Attachments = append(out.Attachments, InboundAttachment{
					FileName:      decodeMIMEHeader(fileName),
					MimeType:      pMedia,
					ContentBase64: base64.StdEncoding.EncodeToString(decoded),
					SizeBytes:     int64(len(decoded)),
				})
				continue
			}
			if err := parseMIMEBody(partCT, partEnc, part, out); err != nil {
				_ = part.Close()
				return err
			}
			_ = part.Close()
		}
		return nil
	}

	data, err := readBoundedBody(r, maxEmailRawBytes)
	if err != nil {
		return err
	}
	decoded := decodeTransferBytes(transferEncoding, data)
	switch mediaType {
	case "text/plain":
		if out.TextBody == "" {
			out.TextBody = strings.TrimSpace(string(decoded))
		}
	case "text/html":
		if out.HTMLBody == "" {
			out.HTMLBody = strings.TrimSpace(string(decoded))
		}
	default:
		name := params["name"]
		if name == "" {
			name = "attachment.bin"
		}
		out.Attachments = append(out.Attachments, InboundAttachment{
			FileName:      decodeMIMEHeader(name),
			MimeType:      mediaType,
			ContentBase64: base64.StdEncoding.EncodeToString(decoded),
			SizeBytes:     int64(len(decoded)),
		})
	}
	return nil
}

func decodeTransferBytes(encoding string, data []byte) []byte {
	if strings.EqualFold(strings.TrimSpace(encoding), "base64") {
		cleaned := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r", ""), "\n", "")
		if dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cleaned)); err == nil {
			return dec
		}
	}
	return data
}

func decodeMIMEHeader(raw string) string {
	dec := new(mime.WordDecoder)
	if decoded, err := dec.DecodeHeader(raw); err == nil {
		return strings.TrimSpace(decoded)
	}
	return strings.TrimSpace(raw)
}

// ParseApprovalReplyCommand detects plaintext approval commands in email replies:
// "/approve <token> [note]", "/reject <token> [note]", "/批准 <token> [note]", "/驳回 <token> [note]".
func ParseApprovalReplyCommand(text string) (actionID, callbackToken, note string, ok bool) {
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, ">") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		cmd := strings.ToLower(fields[0])
		switch cmd {
		case "/approve", "/批准", "/同意":
			actionID = "approve"
		case "/reject", "/驳回", "/拒绝":
			actionID = "reject"
		default:
			continue
		}
		tok := strings.TrimSpace(fields[1])
		if len(tok) == 0 || len(tok) > 32 {
			return "", "", "", false
		}
		if len(fields) > 2 {
			note = strings.TrimSpace(strings.Join(fields[2:], " "))
		}
		return actionID, tok, note, true
	}
	return "", "", "", false
}
