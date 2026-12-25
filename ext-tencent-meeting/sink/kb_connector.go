package sink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"

	"github.com/fdbase/plugins/ext-tencent-meeting/normalizer"
	"github.com/fdbase/plugins/ext-tencent-meeting/security"
	"github.com/fdbase/plugins/ext-tencent-meeting/store"
)

const (
	// DefaultPluginSlug is the canonical extension slug for Tencent Meeting.
	DefaultPluginSlug = "ext-tencent-meeting"

	// MaxConnectorAttachmentBytes enforces FDBase kbconnectors/service.go 32 MiB StreamURL cap.
	MaxConnectorAttachmentBytes int64 = 32 << 20

	// DefaultSyncDeltaPageSize is used when ConnectorSyncDeltaInput.Limit is omitted.
	DefaultSyncDeltaPageSize = 50

	// MaxSyncDeltaPageSize caps items per connector.sync_delta page (host loops up to 50 pages x 100).
	MaxSyncDeltaPageSize = 100

	defaultSearchLimit = 20
	maxSearchLimit     = 100
)

// KBConnectorConfig configures Sink A1 (cap.kb.connector/v1, fdb.search.provider, fdb.resource.resolver).
type KBConnectorConfig struct {
	Store              store.Store
	PluginSlug         string
	AllowedDomains     []string
	AllowInternalHosts []string
	WebhookActive      bool
	// LiveHealthProbe optionally runs an upstream connectivity probe (e.g., Enterprise API / tmeet CLI).
	LiveHealthProbe func(ctx context.Context, in extsdk.ConnectorHealthProbeInput) *extsdk.ConnectorHealthProbeOutput
}

// KBConnector implements Sink A1: cap.kb.connector/v1 handlers plus federated search and resource resolution.
// NOTE: connector.* tools MUST be invoked point-to-point via MethodToolInvoke and NEVER listed in tool.list
// to avoid global hub.go tool name collisions with ext-conn-feishu-docs / ext-conn-notion.
type KBConnector struct {
	store              store.Store
	pluginSlug         string
	allowedDomains     []string
	allowInternalHosts []string
	webhookActive      bool
	liveHealthProbe    func(ctx context.Context, in extsdk.ConnectorHealthProbeInput) *extsdk.ConnectorHealthProbeOutput
}

// NewKBConnector constructs a configured KBConnector sink.
func NewKBConnector(cfg KBConnectorConfig) *KBConnector {
	slug := strings.TrimSpace(cfg.PluginSlug)
	if slug == "" {
		slug = DefaultPluginSlug
	}
	domains := cfg.AllowedDomains
	if len(domains) == 0 {
		domains = append([]string(nil), security.DefaultEgressDomains...)
	} else {
		domains = append([]string(nil), domains...)
	}
	return &KBConnector{
		store:              cfg.Store,
		pluginSlug:         slug,
		allowedDomains:     domains,
		allowInternalHosts: append([]string(nil), cfg.AllowInternalHosts...),
		webhookActive:      cfg.WebhookActive,
		liveHealthProbe:    cfg.LiveHealthProbe,
	}
}

// HandleToolInvoke routes point-to-point cap.kb.connector/v1 tool invocations.
func (c *KBConnector) HandleToolInvoke(ctx context.Context, inv extsdk.ToolInvocation) (*extsdk.ToolResult, error) {
	switch inv.ToolName {
	case extsdk.ToolConnectorHealthProbe:
		var in extsdk.ConnectorHealthProbeInput
		if len(inv.Arguments) > 0 {
			if err := json.Unmarshal(inv.Arguments, &in); err != nil {
				return nil, &wireclient.RPCError{
					Code:    wireclient.CodeInvalidParams,
					Message: security.ScrubSecrets(err.Error()),
				}
			}
		}
		out := c.HealthProbe(ctx, in)
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: "marshal health_probe output failed"}
		}
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorSyncDelta:
		var in extsdk.ConnectorSyncDeltaInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{
				Code:    wireclient.CodeInvalidParams,
				Message: security.ScrubSecrets(err.Error()),
			}
		}
		if err := in.Validate(); err != nil {
			return nil, &wireclient.RPCError{
				Code:    wireclient.CodeInvalidParams,
				Message: security.ScrubSecrets(err.Error(), collectSecretMapValues(in.Secrets)...),
			}
		}
		out, err := c.SyncDelta(ctx, in)
		if err != nil {
			secrets := collectSecretMapValues(in.Secrets)
			return &extsdk.ToolResult{
				Content: security.ScrubSecrets(err.Error(), secrets...),
				IsError: true,
			}, nil
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: "marshal sync_delta output failed"}
		}
		return &extsdk.ToolResult{Data: raw}, nil

	case extsdk.ToolConnectorResolveACL:
		var in extsdk.ConnectorResolveACLInput
		if err := json.Unmarshal(inv.Arguments, &in); err != nil {
			return nil, &wireclient.RPCError{
				Code:    wireclient.CodeInvalidParams,
				Message: security.ScrubSecrets(err.Error()),
			}
		}
		out := c.ResolveACL(ctx, in)
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: "marshal resolve_acl output failed"}
		}
		return &extsdk.ToolResult{Data: raw}, nil

	default:
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeMethodNotFound,
			Message: fmt.Sprintf("unknown connector tool %q", inv.ToolName),
		}
	}
}

// HealthProbe implements `connector.health_probe`.
func (c *KBConnector) HealthProbe(ctx context.Context, in extsdk.ConnectorHealthProbeInput) extsdk.ConnectorHealthProbeOutput {
	now := time.Now().UTC()
	secretVals := collectSecretMapValues(in.Secrets)

	if c == nil || c.store == nil {
		return extsdk.ConnectorHealthProbeOutput{
			OK:        false,
			Status:    extsdk.ConnectorStatusError,
			Message:   "tencent meeting store unavailable",
			CheckedAt: now,
		}
	}

	// Check persisted quota circuit breaker (e.g., tmeet 500246 cooldown).
	if space := strings.TrimSpace(in.SpaceSlug); space != "" {
		if b, err := c.store.GetSyncBinding(ctx, space); err == nil && b != nil {
			if b.QuotaBlockedUntil != nil && now.Before(*b.QuotaBlockedUntil) {
				resetAt := b.QuotaBlockedUntil.UTC()
				return extsdk.ConnectorHealthProbeOutput{
					OK:                 false,
					Status:             extsdk.ConnectorStatusError,
					RateLimitRemaining: 0,
					RateLimitResetAt:   &resetAt,
					WebhookActive:      c.webhookActive,
					Message:            "tencent meeting quota circuit breaker active (500246 cooldown)",
					CheckedAt:          now,
				}
			}
		}
	}

	if c.liveHealthProbe != nil {
		if probed := c.liveHealthProbe(ctx, in); probed != nil {
			out := *probed
			if out.CheckedAt.IsZero() {
				out.CheckedAt = now
			}
			out.Message = security.ScrubSecrets(out.Message, secretVals...)
			return out
		}
	}

	authMode, _ := in.Config["auth_mode"].(string)
	authMode = strings.TrimSpace(authMode)
	if authMode == "enterprise_aksk" {
		sid := strings.TrimSpace(in.Secrets["secret_id"])
		skey := strings.TrimSpace(in.Secrets["secret_key"])
		if sid == "" || skey == "" {
			return extsdk.ConnectorHealthProbeOutput{
				OK:             false,
				Status:         extsdk.ConnectorStatusReauthRequired,
				ReauthRequired: true,
				Message:        "enterprise_aksk mode requires secret_id and secret_key",
				CheckedAt:      now,
			}
		}
	}

	msg := fmt.Sprintf("tencent meeting connector ready (storage=%s)", c.store.Mode())
	return extsdk.ConnectorHealthProbeOutput{
		OK:            true,
		Status:        extsdk.ConnectorStatusReady,
		WebhookActive: c.webhookActive,
		Message:       security.ScrubSecrets(msg, secretVals...),
		CheckedAt:     now,
	}
}

// SyncDelta implements `connector.sync_delta` with incremental cursor pagination (max 100 items/page),
// deterministic external_rev bumping on monotonic upgrades, and strict 32 MiB attachment StreamURL gating.
func (c *KBConnector) SyncDelta(ctx context.Context, in extsdk.ConnectorSyncDeltaInput) (*extsdk.ConnectorSyncDeltaOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := in.Validate(); err != nil {
		return nil, err
	}
	if c == nil || c.store == nil {
		return nil, errors.New("tencent meeting store unavailable")
	}

	limit := in.Limit
	if limit <= 0 {
		limit = DefaultSyncDeltaPageSize
	}
	if limit > MaxSyncDeltaPageSize {
		limit = MaxSyncDeltaPageSize
	}

	prevCursor := strings.TrimSpace(in.Cursor)
	records, nextCursor, err := c.store.ListMeetingImports(ctx, store.ListMeetingsFilter{
		SpaceSlug: strings.TrimSpace(in.SpaceSlug),
		Cursor:    prevCursor,
		Limit:     limit,
	})
	if err != nil {
		return nil, fmt.Errorf("list meeting imports: %w", err)
	}

	nextCursor = strings.TrimSpace(nextCursor)
	hasMore := nextCursor != ""
	if hasMore && nextCursor == prevCursor {
		hasMore = false
		nextCursor = ""
	}

	items := make([]extsdk.ExternalDocDelta, 0, len(records))
	for _, rec := range records {
		delta, err := c.recordToExternalDocDelta(in.SpaceSlug, rec)
		if err != nil {
			return nil, fmt.Errorf("build delta for meeting %q: %w", rec.ID, err)
		}
		items = append(items, delta)
	}

	out := &extsdk.ConnectorSyncDeltaOutput{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}
	if err := out.Validate(); err != nil {
		return nil, fmt.Errorf("validate sync_delta output: %w", err)
	}
	return out, nil
}

// ResolveACL implements `connector.resolve_acl` using fail-closed `intersection` semantics.
// Only explicitly recognized Tencent Meeting user/department/email principals produce mappings;
// unknown, malformed, empty, or wildcard principals are strictly dropped (zero implicit grants).
func (c *KBConnector) ResolveACL(_ context.Context, in extsdk.ConnectorResolveACLInput) *extsdk.ConnectorResolveACLOutput {
	tenantKey, _ := in.Config["tenant_key"].(string)
	tenantKey = strings.TrimSpace(tenantKey)

	all := make([]extsdk.ExternalACLSubjectMapping, 0, len(in.ExternalPrincipals))
	seen := make(map[string]struct{}, len(in.ExternalPrincipals))

	for _, raw := range in.ExternalPrincipals {
		p := strings.TrimSpace(raw)
		if p == "" || isWildcardPrincipal(p) {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}

		mapping, ok := mapTencentMeetingPrincipal(p, tenantKey)
		if !ok {
			continue
		}
		if err := mapping.Validate(); err != nil {
			continue
		}
		seen[p] = struct{}{}
		all = append(all, mapping)
	}

	// Optional cursor pagination over resolved mappings (max 100 per page).
	limit := in.Limit
	if limit <= 0 || limit > MaxSyncDeltaPageSize {
		limit = MaxSyncDeltaPageSize
	}
	offset := 0
	if cur := strings.TrimSpace(in.Cursor); cur != "" {
		if v, err := strconv.Atoi(cur); err == nil && v >= 0 {
			offset = v
		}
	}
	if offset >= len(all) {
		return &extsdk.ConnectorResolveACLOutput{
			Mappings: []extsdk.ExternalACLSubjectMapping{},
		}
	}
	end := offset + limit
	nextCursor := ""
	hasMore := false
	if end < len(all) {
		nextCursor = strconv.Itoa(end)
		hasMore = true
	} else {
		end = len(all)
	}

	return &extsdk.ConnectorResolveACLOutput{
		Mappings:   all[offset:end],
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}
}

// HandleSearch implements `fdb.search.provider` (`search.query`) for Tencent Meeting imports.
func (c *KBConnector) HandleSearch(ctx context.Context, principal extsdk.Principal, query extsdk.SearchQuery) (*extsdk.SearchResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || c.store == nil {
		return &extsdk.SearchResponse{Hits: []extsdk.SearchHit{}}, nil
	}

	limit := query.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	allowedSpaces := resolveSearchSpaces(principal, query.SpaceSlugs)
	// Fail-closed: if caller provided space_roles or space_slugs and intersection is empty, return 0 hits.
	if allowedSpaces != nil && len(allowedSpaces) == 0 {
		return &extsdk.SearchResponse{Hits: []extsdk.SearchHit{}}, nil
	}

	q := strings.TrimSpace(query.Query)
	lowerQ := strings.ToLower(q)

	var matched []store.MeetingImportRecord
	var nextCursor string
	if len(allowedSpaces) == 1 {
		recs, cur, err := c.store.ListMeetingImports(ctx, store.ListMeetingsFilter{
			SpaceSlug: allowedSpaces[0],
			Cursor:    strings.TrimSpace(query.Cursor),
			Limit:     limit,
			Query:     q,
		})
		if err != nil {
			return nil, fmt.Errorf("search meeting imports: %w", err)
		}
		matched = recs
		nextCursor = cur
	} else if len(allowedSpaces) > 1 {
		for _, sp := range allowedSpaces {
			recs, _, err := c.store.ListMeetingImports(ctx, store.ListMeetingsFilter{
				SpaceSlug: sp,
				Limit:     limit,
				Query:     q,
			})
			if err != nil {
				return nil, fmt.Errorf("search meeting imports in space %q: %w", sp, err)
			}
			matched = append(matched, recs...)
			if len(matched) >= limit {
				matched = matched[:limit]
				break
			}
		}
	} else {
		recs, cur, err := c.store.ListMeetingImports(ctx, store.ListMeetingsFilter{
			Cursor: strings.TrimSpace(query.Cursor),
			Limit:  limit,
			Query:  q,
		})
		if err != nil {
			return nil, fmt.Errorf("search meeting imports: %w", err)
		}
		matched = recs
		nextCursor = cur
	}

	hits := make([]extsdk.SearchHit, 0, len(matched))
	for _, rec := range matched {
		uri, err := extsdk.FormatConnectorDocURI(rec.SpaceSlug, c.pluginSlug, rec.ID)
		if err != nil {
			continue
		}
		score, snippet := scoreAndSnippet(rec, lowerQ)
		hits = append(hits, extsdk.SearchHit{
			URI:       uri,
			Title:     normalizer.SanitizeUntrustedText(rec.Payload.Title),
			Snippet:   snippet,
			Kind:      "doc",
			Provider:  "ext:" + c.pluginSlug,
			SpaceSlug: rec.SpaceSlug,
			Score:     score,
			UpdatedAt: rec.UpdatedAt,
			Metadata: map[string]any{
				"source_channel": rec.Payload.SourceChannel,
				"quality_rank":   int(rec.QualityRank),
				"canonical_key":  rec.CanonicalKey,
				"fdb_meeting_id": rec.FDBMeetingID,
				"vfs_rel_path":   rec.VFSRelPath,
			},
		})
	}

	return &extsdk.SearchResponse{
		Hits:       hits,
		NextCursor: nextCursor,
		TotalHint:  len(hits),
	}, nil
}

// HandleResolve implements `fdb.resource.resolver` (`resource.resolve`) for
// `fdb://<space>/ext:ext-tencent-meeting/doc/<id>`.
func (c *KBConnector) HandleResolve(ctx context.Context, principal extsdk.Principal, rawURI string) (*extsdk.ResolvedResource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parsed, err := extsdk.ParseURI(rawURI)
	if err != nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInvalidParams, Message: err.Error()}
	}
	expectedProvider := "ext:" + c.pluginSlug
	if parsed.Provider != expectedProvider {
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("unsupported provider %q (expected %q)", parsed.Provider, expectedProvider),
		}
	}
	if parsed.Kind != "doc" {
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("unsupported resource kind %q (expected \"doc\")", parsed.Kind),
		}
	}
	if !principalAllowsSpace(principal, parsed.Space) {
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("access denied to space %q", parsed.Space),
		}
	}
	if c == nil || c.store == nil {
		return nil, &wireclient.RPCError{Code: wireclient.CodeInternalError, Message: "store unavailable"}
	}

	rec, err := c.store.GetMeetingImport(ctx, parsed.ResourceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			rec, err = c.store.FindMeetingByAlias(ctx, parsed.Space, parsed.ResourceID, parsed.ResourceID, parsed.ResourceID)
		}
		if err != nil {
			return nil, &wireclient.RPCError{
				Code:    wireclient.CodeInvalidParams,
				Message: fmt.Sprintf("meeting resource %q not found", parsed.ResourceID),
			}
		}
	}
	// Fail-closed cross-space isolation check.
	if rec.SpaceSlug != parsed.Space {
		return nil, &wireclient.RPCError{
			Code:    wireclient.CodeInvalidParams,
			Message: fmt.Sprintf("meeting resource %q not found in space %q", parsed.ResourceID, parsed.Space),
		}
	}

	summary := ""
	if rec.Payload.AISummary != nil && strings.TrimSpace(rec.Payload.AISummary.Overview) != "" {
		summary = normalizer.SanitizeUntrustedText(rec.Payload.AISummary.Overview)
	} else if len(rec.Payload.Segments) > 0 {
		summary = normalizer.SanitizeUntrustedText(rec.Payload.Segments[0].Text)
	}
	if len(summary) > 400 {
		summary = summary[:400]
	}

	meta := map[string]any{
		"source_channel":   rec.Payload.SourceChannel,
		"quality_rank":     int(rec.QualityRank),
		"canonical_key":    rec.CanonicalKey,
		"kb_external_rev":  rec.KBExternalRev,
		"download_allowed": rec.Payload.SourcePerms.DownloadAllowed,
	}
	if rec.FDBMeetingID != "" {
		meta["fdb_meeting_id"] = rec.FDBMeetingID
	}
	if rec.VFSRelPath != "" {
		meta["vfs_rel_path"] = rec.VFSRelPath
	}
	if rec.RecordFileID != "" {
		meta["record_file_id"] = rec.RecordFileID
	}
	if rec.SharingID != "" {
		meta["sharing_id"] = rec.SharingID
	}

	return &extsdk.ResolvedResource{
		URI:       parsed.String(),
		Title:     normalizer.SanitizeUntrustedText(rec.Payload.Title),
		Kind:      parsed.Kind,
		Provider:  parsed.Provider,
		SpaceSlug: rec.SpaceSlug,
		MimeType:  "text/markdown",
		Summary:   summary,
		UpdatedAt: rec.UpdatedAt,
		Metadata:  meta,
	}, nil
}

// ComputeExternalRev returns a deterministic external revision string that bumps on every upgrade.
func ComputeExternalRev(kbRev int64, contentSHA256 string) string {
	if kbRev <= 0 {
		kbRev = 1
	}
	short := strings.TrimSpace(contentSHA256)
	if len(short) > 12 {
		short = short[:12]
	}
	if short == "" {
		return fmt.Sprintf("v%d", kbRev)
	}
	return fmt.Sprintf("v%d-%s", kbRev, short)
}

func (c *KBConnector) recordToExternalDocDelta(spaceSlug string, rec store.MeetingImportRecord) (extsdk.ExternalDocDelta, error) {
	space := strings.TrimSpace(spaceSlug)
	if space == "" {
		space = rec.SpaceSlug
	}
	sha := strings.TrimSpace(rec.ContentSHA256)
	if sha == "" {
		sha = normalizer.ComputeContentSHA256(&rec.Payload)
	}
	extRev := ComputeExternalRev(rec.KBExternalRev, sha)

	relPath := sanitizeRelPath(rec.VFSRelPath)
	if relPath == "" {
		relPath = BuildVFSPath(&rec.Payload)
	}

	md := normalizer.RenderMarkdown(&rec.Payload)

	attachments := make([]extsdk.ConnectorAttachmentRef, 0, len(rec.Payload.MediaRefs))
	largeMediaMeta := make([]map[string]any, 0)
	extraLinks := make([]string, 0)
	externalURL := ""

	for idx, mr := range rec.Payload.MediaRefs {
		playbackURL := c.pickSafeExternalURL(mr.URI)
		if playbackURL == "" {
			playbackURL = c.pickSafeExternalURL(mr.StreamURL)
		}
		if externalURL == "" && playbackURL != "" && (mr.Kind == "playback_url" || mr.Kind == "video") {
			externalURL = playbackURL
		}

		// Build a valid fdb:// URI reference for out-of-band identification.
		mediaURI := formatMediaFDBURI(space, c.pluginSlug, rec.ID, idx)
		filename := sanitizeAttachmentFilename(mr.Name, mr.Kind, idx)

		// Enforce strict 32 MiB StreamURL cap!
		if mr.SizeBytes > MaxConnectorAttachmentBytes {
			// Omit StreamURL completely for > 32 MiB recordings (e.g., MP4).
			// Preserve playback link in Markdown body + Metadata + fdb:// URI reference.
			if mediaURI != "" {
				attachments = append(attachments, extsdk.ConnectorAttachmentRef{
					URI:       mediaURI,
					StreamURL: "",
					Filename:  filename,
					MimeType:  strings.TrimSpace(mr.MIMEType),
					SizeBytes: mr.SizeBytes,
				})
			}
			entry := map[string]any{
				"name":       filename,
				"kind":       mr.Kind,
				"mime_type":  mr.MIMEType,
				"size_bytes": mr.SizeBytes,
				"uri":        mediaURI,
				"reason":     "exceeds_32mib_stream_limit",
			}
			if playbackURL != "" {
				entry["playback_url"] = playbackURL
				if !strings.Contains(md, playbackURL) {
					extraLinks = append(extraLinks, fmt.Sprintf("- [%s](%s) (`%s`, %d bytes, playback link)", filename, playbackURL, mr.Kind, mr.SizeBytes))
				}
			}
			largeMediaMeta = append(largeMediaMeta, entry)
			continue
		}

		// For <= 32 MiB attachments: only populate StreamURL if it passes outbound allowlist & hygiene.
		safeStreamURL := c.sanitizeStreamURL(mr.StreamURL)
		sizeBytes := mr.SizeBytes
		if sizeBytes < 0 {
			sizeBytes = 0
		}
		if safeStreamURL != "" {
			attachments = append(attachments, extsdk.ConnectorAttachmentRef{
				URI:       mediaURI,
				StreamURL: safeStreamURL,
				Filename:  filename,
				MimeType:  strings.TrimSpace(mr.MIMEType),
				SizeBytes: sizeBytes,
			})
		} else if strings.HasPrefix(strings.TrimSpace(mr.URI), extsdk.URIScheme) {
			if parsed, err := extsdk.ParseURI(strings.TrimSpace(mr.URI)); err == nil {
				attachments = append(attachments, extsdk.ConnectorAttachmentRef{
					URI:       parsed.String(),
					Filename:  filename,
					MimeType:  strings.TrimSpace(mr.MIMEType),
					SizeBytes: sizeBytes,
				})
			}
		} else if playbackURL != "" && !strings.Contains(md, playbackURL) {
			extraLinks = append(extraLinks, fmt.Sprintf("- [%s](%s) (`%s`)", filename, playbackURL, mr.Kind))
		}
	}

	if len(extraLinks) > 0 {
		md = strings.TrimRight(md, "\n") + "\n\n## Recording Playback Links\n\n" + strings.Join(extraLinks, "\n") + "\n"
	}

	aclPrincipals := extractACLPrincipals(&rec.Payload)

	meta := map[string]any{
		"source":           "tencent_meeting",
		"source_channel":   rec.Payload.SourceChannel,
		"quality_rank":     int(rec.QualityRank),
		"canonical_key":    rec.CanonicalKey,
		"content_sha256":   sha,
		"acl_mirror_mode":  extsdk.ConnectorACLMirrorIntersection,
		"download_allowed": rec.Payload.SourcePerms.DownloadAllowed,
	}
	if rec.RecordFileID != "" {
		meta["record_file_id"] = rec.RecordFileID
	}
	if rec.SharingID != "" {
		meta["sharing_id"] = rec.SharingID
	}
	if rec.MeetingID != "" {
		meta["meeting_id"] = rec.MeetingID
	}
	if rec.Payload.ExternalIDs.MeetingCode != "" {
		meta["meeting_code"] = rec.Payload.ExternalIDs.MeetingCode
	}
	if rec.FDBMeetingID != "" {
		meta["fdb_meeting_id"] = rec.FDBMeetingID
	}
	if rec.VFSRelPath != "" {
		meta["vfs_rel_path"] = rec.VFSRelPath
	}
	if rec.Payload.SourcePerms.AccessLevel != "" {
		meta["access_level"] = rec.Payload.SourcePerms.AccessLevel
	}
	if len(largeMediaMeta) > 0 {
		meta["large_media_refs"] = largeMediaMeta
	}

	updatedAt := rec.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}

	return extsdk.ExternalDocDelta{
		ExternalID:      rec.ID,
		ExternalRev:     extRev,
		Title:           normalizer.SanitizeUntrustedText(rec.Payload.Title),
		RelPath:         relPath,
		ExternalURL:     externalURL,
		ContentMarkdown: md,
		MimeType:        "text/markdown",
		Attachments:     attachments,
		ACLPrincipals:   aclPrincipals,
		Metadata:        meta,
		UpdatedAt:       updatedAt,
	}, nil
}

func (c *KBConnector) sanitizeStreamURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(strings.ToLower(trimmed), "data:") {
		return ""
	}
	u, err := security.ValidateOutboundURL(trimmed, c.allowedDomains, c.allowInternalHosts)
	if err != nil {
		return ""
	}
	u.User = nil
	return stripSensitiveQueryParams(u)
}

func (c *KBConnector) pickSafeExternalURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(strings.ToLower(trimmed), "data:") {
		return ""
	}
	u, err := security.ValidateOutboundURL(trimmed, c.allowedDomains, c.allowInternalHosts)
	if err != nil {
		return ""
	}
	u.User = nil
	return stripSensitiveQueryParams(u)
}

func stripSensitiveQueryParams(u *url.URL) string {
	if u == nil {
		return ""
	}
	q := u.Query()
	for k := range q {
		lk := strings.ToLower(strings.TrimSpace(k))
		if strings.Contains(lk, "token") ||
			strings.Contains(lk, "secret") ||
			strings.Contains(lk, "password") ||
			strings.Contains(lk, "cookie") ||
			strings.Contains(lk, "auth") ||
			lk == "pat" {
			q.Del(k)
		}
	}
	cp := *u
	cp.RawQuery = q.Encode()
	return cp.String()
}

func formatMediaFDBURI(spaceSlug, pluginSlug, externalID string, idx int) string {
	u := extsdk.ResourceURI{
		Space:      strings.TrimSpace(spaceSlug),
		Provider:   "ext:" + strings.TrimSpace(pluginSlug),
		Kind:       "doc",
		ResourceID: strings.TrimSpace(externalID),
		Anchor:     fmt.Sprintf("media-%d", idx),
	}
	formatted, err := u.FormatValidated()
	if err != nil {
		return ""
	}
	return formatted
}

func sanitizeAttachmentFilename(name, kind string, idx int) string {
	clean := strings.TrimSpace(normalizer.SanitizeUntrustedText(name))
	clean = strings.ReplaceAll(clean, "\\", "/")
	clean = path.Base(clean)
	clean = strings.ReplaceAll(clean, "..", "_")
	clean = strings.ReplaceAll(clean, "/", "_")
	clean = strings.Trim(clean, ". ")
	if clean == "" || clean == "." {
		k := strings.TrimSpace(kind)
		if k == "" {
			k = "attachment"
		}
		clean = fmt.Sprintf("%s-%d.bin", k, idx)
	}
	return clean
}

func sanitizeRelPath(rel string) string {
	p := strings.TrimSpace(rel)
	if p == "" || strings.Contains(p, "..") || strings.ContainsRune(p, '\\') || strings.ContainsRune(p, 0) {
		return ""
	}
	return strings.TrimPrefix(p, "/")
}

func extractACLPrincipals(p *normalizer.CanonicalMeetingPayload) []string {
	if p == nil || len(p.Participants) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(p.Participants))
	out := make([]string, 0, len(p.Participants))
	for _, pt := range p.Participants {
		uid := strings.TrimSpace(pt.UserID)
		if uid == "" || isWildcardPrincipal(uid) {
			continue
		}
		var principal string
		if isValidEmail(uid) {
			principal = extsdk.PrincipalPrefixEmail + strings.ToLower(uid)
		} else {
			principal = extsdk.PrincipalPrefixExtUser + "wemeet:" + uid
		}
		if _, dup := seen[principal]; dup {
			continue
		}
		seen[principal] = struct{}{}
		out = append(out, principal)
	}
	return out
}

func mapTencentMeetingPrincipal(p, tenantKey string) (extsdk.ExternalACLSubjectMapping, bool) {
	switch {
	case strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"wemeet:"):
		extID := strings.TrimSpace(strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"wemeet:"))
		if extID == "" || isWildcardPrincipal(extID) {
			return extsdk.ExternalACLSubjectMapping{}, false
		}
		return extsdk.ExternalACLSubjectMapping{
			ExternalPrincipal: p,
			SubjectType:       "user",
			Provider:          "wemeet",
			TenantKey:         tenantKey,
			ExternalID:        extID,
		}, true

	case strings.HasPrefix(p, extsdk.PrincipalPrefixExtUser+"tencent_meeting:"):
		extID := strings.TrimSpace(strings.TrimPrefix(p, extsdk.PrincipalPrefixExtUser+"tencent_meeting:"))
		if extID == "" || isWildcardPrincipal(extID) {
			return extsdk.ExternalACLSubjectMapping{}, false
		}
		return extsdk.ExternalACLSubjectMapping{
			ExternalPrincipal: p,
			SubjectType:       "user",
			Provider:          "wemeet",
			TenantKey:         tenantKey,
			ExternalID:        extID,
		}, true

	case strings.HasPrefix(p, extsdk.PrincipalPrefixExtDept+"wemeet:"):
		extID := strings.TrimSpace(strings.TrimPrefix(p, extsdk.PrincipalPrefixExtDept+"wemeet:"))
		if extID == "" || isWildcardPrincipal(extID) {
			return extsdk.ExternalACLSubjectMapping{}, false
		}
		return extsdk.ExternalACLSubjectMapping{
			ExternalPrincipal: p,
			SubjectType:       "department",
			Provider:          "wemeet",
			TenantKey:         tenantKey,
			ExternalID:        extID,
		}, true

	case strings.HasPrefix(p, extsdk.PrincipalPrefixExtDept+"tencent_meeting:"):
		extID := strings.TrimSpace(strings.TrimPrefix(p, extsdk.PrincipalPrefixExtDept+"tencent_meeting:"))
		if extID == "" || isWildcardPrincipal(extID) {
			return extsdk.ExternalACLSubjectMapping{}, false
		}
		return extsdk.ExternalACLSubjectMapping{
			ExternalPrincipal: p,
			SubjectType:       "department",
			Provider:          "wemeet",
			TenantKey:         tenantKey,
			ExternalID:        extID,
		}, true

	case strings.HasPrefix(p, extsdk.PrincipalPrefixEmail):
		em := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(p, extsdk.PrincipalPrefixEmail)))
		if !isValidEmail(em) {
			return extsdk.ExternalACLSubjectMapping{}, false
		}
		return extsdk.ExternalACLSubjectMapping{
			ExternalPrincipal: p,
			SubjectType:       "user",
			Provider:          "wemeet",
			TenantKey:         tenantKey,
			ExternalID:        em,
			Email:             em,
		}, true

	default:
		// Fail-closed: drop unknown prefixes, org:*, user:*, or arbitrary strings.
		return extsdk.ExternalACLSubjectMapping{}, false
	}
}

func isWildcardPrincipal(s string) bool {
	ls := strings.ToLower(strings.TrimSpace(s))
	if ls == "" || strings.Contains(ls, "*") {
		return true
	}
	switch ls {
	case "all", "everyone", "public", "anonymous", "any", "org:all":
		return true
	default:
		return false
	}
}

func isValidEmail(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n*<>\"'") {
		return false
	}
	parts := strings.Split(s, "@")
	if len(parts) != 2 {
		return false
	}
	return parts[0] != "" && strings.Contains(parts[1], ".") && !strings.HasPrefix(parts[1], ".") && !strings.HasSuffix(parts[1], ".")
}

func resolveSearchSpaces(principal extsdk.Principal, requested []string) []string {
	hasPrincipalRestriction := len(principal.SpaceRoles) > 0
	if len(requested) > 0 {
		out := make([]string, 0, len(requested))
		for _, sp := range requested {
			s := strings.TrimSpace(sp)
			if s == "" {
				continue
			}
			if hasPrincipalRestriction {
				if _, ok := principal.SpaceRoles[s]; !ok {
					continue
				}
			}
			out = append(out, s)
		}
		return out
	}
	if strings.TrimSpace(principal.SpaceSlug) != "" {
		s := strings.TrimSpace(principal.SpaceSlug)
		if hasPrincipalRestriction {
			if _, ok := principal.SpaceRoles[s]; !ok {
				return []string{}
			}
		}
		return []string{s}
	}
	if hasPrincipalRestriction {
		out := make([]string, 0, len(principal.SpaceRoles))
		for sp := range principal.SpaceRoles {
			if s := strings.TrimSpace(sp); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func principalAllowsSpace(principal extsdk.Principal, spaceSlug string) bool {
	s := strings.TrimSpace(spaceSlug)
	if s == "" {
		return false
	}
	if len(principal.SpaceRoles) > 0 {
		_, ok := principal.SpaceRoles[s]
		return ok
	}
	if strings.TrimSpace(principal.SpaceSlug) != "" {
		return strings.TrimSpace(principal.SpaceSlug) == s
	}
	return true
}

func scoreAndSnippet(rec store.MeetingImportRecord, lowerQuery string) (float64, string) {
	title := normalizer.SanitizeUntrustedText(rec.Payload.Title)
	if lowerQuery != "" && strings.Contains(strings.ToLower(title), lowerQuery) {
		if rec.Payload.AISummary != nil && strings.TrimSpace(rec.Payload.AISummary.Overview) != "" {
			return 1.0, truncateSnippet(normalizer.SanitizeUntrustedText(rec.Payload.AISummary.Overview), 220)
		}
		return 1.0, truncateSnippet(title, 220)
	}
	if rec.Payload.AISummary != nil {
		ov := normalizer.SanitizeUntrustedText(rec.Payload.AISummary.Overview)
		if lowerQuery != "" && strings.Contains(strings.ToLower(ov), lowerQuery) {
			return 0.85, truncateSnippet(ov, 220)
		}
	}
	for _, seg := range rec.Payload.Segments {
		txt := normalizer.SanitizeUntrustedText(seg.Text)
		if lowerQuery == "" || strings.Contains(strings.ToLower(txt), lowerQuery) {
			line := fmt.Sprintf("[%s] %s: %s", normalizer.FormatTimestampMS(seg.StartMS), normalizer.SanitizeUntrustedText(seg.SpeakerName), txt)
			if lowerQuery != "" {
				return 0.7, truncateSnippet(line, 220)
			}
			return 0.5, truncateSnippet(line, 220)
		}
	}
	if rec.Payload.AISummary != nil && strings.TrimSpace(rec.Payload.AISummary.Overview) != "" {
		return 0.5, truncateSnippet(normalizer.SanitizeUntrustedText(rec.Payload.AISummary.Overview), 220)
	}
	return 0.5, truncateSnippet(title, 220)
}

func truncateSnippet(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "..."
}

func collectSecretMapValues(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	vals := make([]string, 0, len(m))
	for _, v := range m {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			vals = append(vals, trimmed)
		}
	}
	return vals
}
