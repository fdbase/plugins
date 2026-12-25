package security

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/textproto"
	"strings"
)

// ParticipantRole represents a principal's relationship to an archived mail message.
type ParticipantRole string

const (
	RoleFrom              ParticipantRole = "from"
	RoleTo                ParticipantRole = "to"
	RoleCc                ParticipantRole = "cc"
	RoleBcc               ParticipantRole = "bcc"
	RoleMailboxOwner      ParticipantRole = "mailbox_owner"
	RoleDelegatedReader   ParticipantRole = "delegated_reader"
	RoleComplianceAuditor ParticipantRole = "compliance_auditor"
)

// Address is a normalized email participant address.
type Address struct {
	Email       string `json:"email"`
	DisplayName string `json:"display_name,omitempty"`
}

// Participant describes a message participant with role metadata.
type Participant struct {
	Email       string          `json:"email"`
	DisplayName string          `json:"display_name,omitempty"`
	Role        ParticipantRole `json:"role"`
}

// BCCProjection represents the role-filtered BCC view returned by APIs.
// Note: Intentionally omits any bcc_count field to eliminate existence side-channels.
type BCCProjection struct {
	BCC     []Address `json:"bcc,omitempty"`
	SelfBCC bool      `json:"self_bcc,omitempty"`
}

// RedactionStats summarizes a streaming SafeEMLRedactor pass.
type RedactionStats struct {
	BytesWritten    int64
	StrippedHeaders []string
	OutputSHA256    string
}

// bccSensitiveHeaders enumerates RFC 5322 and MTA envelope headers that may leak BCC recipients.
var bccSensitiveHeaders = map[string]struct{}{
	"bcc":                                 {},
	"x-bcc":                               {},
	"resent-bcc":                          {},
	"x-ms-exchange-organization-bcc":      {},
	"x-original-to":                       {},
	"delivered-to":                        {},
	"envelope-to":                         {},
	"x-envelope-to":                       {},
	"apparently-to":                       {},
	"x-rcpt-to":                           {},
	"x-ms-exchange-organization-rcpt-to":  {},
	"x-google-original-bcc":               {},
	"x-exmail-bcc":                        {},
}

// IsBCCSensitiveHeader reports whether a mail header name can leak blind carbon copy recipients.
func IsBCCSensitiveHeader(name string) bool {
	_, ok := bccSensitiveHeaders[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// RedactHeadersMap returns a deep copy of headers with all BCC and envelope recipient headers removed.
// Used when populating headers_safe_json on ingest.
func RedactHeadersMap(headers map[string][]string) map[string][]string {
	if len(headers) == 0 {
		return map[string][]string{}
	}
	out := make(map[string][]string, len(headers))
	for k, vals := range headers {
		if IsBCCSensitiveHeader(k) {
			continue
		}
		cp := make([]string, len(vals))
		copy(cp, vals)
		out[k] = cp
	}
	return out
}

// SanitizePublicParticipants strips all BCC participants so they never enter
// EmailThread.participants_public, search indexes, or shared LLM summaries.
func SanitizePublicParticipants(participants []Participant) []Participant {
	if len(participants) == 0 {
		return nil
	}
	out := make([]Participant, 0, len(participants))
	for _, p := range participants {
		if p.Role == RoleBcc {
			continue
		}
		out = append(out, p)
	}
	return out
}

// CanViewFullBCC reports whether a participant role is permitted to see the complete BCC list
// and download the unredacted raw RFC 5322 .eml artifact.
func CanViewFullBCC(role ParticipantRole) bool {
	return role == RoleFrom || role == RoleComplianceAuditor
}

// ProjectBCCForRole enforces the 3-tier BCC visibility matrix:
//   - From / ComplianceAuditor: full BCC list.
//   - Bcc recipient: self_bcc=true ONLY (never exposes peer BCC recipients).
//   - To / Cc / MailboxOwner / DelegatedReader / Public: zero BCC info and zero bcc_count.
func ProjectBCCForRole(role ParticipantRole, viewerEmail string, bccList []Address) BCCProjection {
	if len(bccList) == 0 {
		return BCCProjection{}
	}
	switch role {
	case RoleFrom, RoleComplianceAuditor:
		cp := make([]Address, len(bccList))
		copy(cp, bccList)
		return BCCProjection{BCC: cp}
	case RoleBcc:
		normViewer := strings.ToLower(strings.TrimSpace(viewerEmail))
		for _, addr := range bccList {
			if normViewer != "" && strings.ToLower(strings.TrimSpace(addr.Email)) == normViewer {
				return BCCProjection{SelfBCC: true}
			}
		}
		return BCCProjection{}
	default:
		return BCCProjection{}
	}
}

// SafeEMLRedactor streams an RFC 5322 .eml message from r to w.
// When allowRawBCC is true (only for From or audited ComplianceAuditor), bytes are streamed untouched.
// When allowRawBCC is false, all top-level BCC/envelope headers (including multi-line folded continuations)
// are stripped in-flight before streaming the body verbatim without buffering the full payload in memory.
func SafeEMLRedactor(r io.Reader, w io.Writer, allowRawBCC bool) (RedactionStats, error) {
	if r == nil || w == nil {
		return RedactionStats{}, errors.New("security: nil reader or writer")
	}

	hasher := sha256.New()
	mw := io.MultiWriter(w, hasher)

	if allowRawBCC {
		n, err := io.Copy(mw, r)
		if err != nil {
			return RedactionStats{}, err
		}
		return RedactionStats{
			BytesWritten: n,
			OutputSHA256: hex.EncodeToString(hasher.Sum(nil)),
		}, nil
	}

	br := bufio.NewReaderSize(r, 32*1024)
	var stats RedactionStats
	skippingContinuation := false

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			// Empty line (\r\n or \n) terminates top-level RFC 5322 headers.
			if bytes.Equal(line, []byte("\r\n")) || bytes.Equal(line, []byte("\n")) {
				n, werr := mw.Write(line)
				stats.BytesWritten += int64(n)
				if werr != nil {
					return stats, werr
				}
				break
			}

			// Folded continuation line starts with SP or HTAB.
			if line[0] == ' ' || line[0] == '\t' {
				if skippingContinuation {
					if err == io.EOF {
						break
					}
					if err != nil {
						return stats, err
					}
					continue
				}
				n, werr := mw.Write(line)
				stats.BytesWritten += int64(n)
				if werr != nil {
					return stats, werr
				}
				if err == io.EOF {
					break
				}
				if err != nil {
					return stats, err
				}
				continue
			}

			// New header field: parse name before ':'.
			colonIdx := bytes.IndexByte(line, ':')
			if colonIdx > 0 {
				hdrName := strings.TrimSpace(string(line[:colonIdx]))
				if IsBCCSensitiveHeader(hdrName) {
					skippingContinuation = true
					stats.StrippedHeaders = append(stats.StrippedHeaders, textproto.CanonicalMIMEHeaderKey(hdrName))
					if err == io.EOF {
						break
					}
					if err != nil {
						return stats, err
					}
					continue
				}
			}

			skippingContinuation = false
			n, werr := mw.Write(line)
			stats.BytesWritten += int64(n)
			if werr != nil {
				return stats, werr
			}
		}

		if err == io.EOF {
			stats.OutputSHA256 = hex.EncodeToString(hasher.Sum(nil))
			return stats, nil
		}
		if err != nil {
			return stats, err
		}
	}

	// Stream remaining message body directly without loading it into memory.
	n, err := io.Copy(mw, br)
	stats.BytesWritten += n
	if err != nil {
		return stats, err
	}
	stats.OutputSHA256 = hex.EncodeToString(hasher.Sum(nil))
	return stats, nil
}
