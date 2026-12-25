package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

const (
	// defaultMaxMediaSizeBytes enforces a 50 MiB per-file default attachment quota.
	defaultMaxMediaSizeBytes int64 = 50 << 20

	// maxConcurrentMediaDownloads caps simultaneous attachment downloads per connector instance.
	maxConcurrentMediaDownloads = 4

	maxMediaDedupEntries = 4096
)

// MediaSinkMeta describes an attachment being streamed into FDBase VFS/BlobStore.
type MediaSinkMeta struct {
	SpaceSlug   string
	FileToken   string
	FieldName   string
	Filename    string
	MimeType    string
	ETag        string
	UploadURL   string
	UploadToken string
}

// ErrMediaSinkUnconfigured is returned when no host VFS endpoint or per-request upload URL is configured.
var ErrMediaSinkUnconfigured = errors.New("host VFS media sink endpoint is not configured")

// HostVFSSinkConfig configures the real streaming HTTP MediaTransferSink targeting FDBase VFS.
type HostVFSSinkConfig struct {
	Endpoint   string
	Token      string
	HTTPClient *http.Client
}

// NewHostVFSMediaSink returns a real streaming MediaTransferSink that uploads attachment bytes
// over HTTP PUT to the FDBase host VFS endpoint (e.g. /api/v1/ext/vfs-stream/{ticket} or a
// configured host VFS upload URL) and returns the host-confirmed fdb:// VFS URI.
// It never discards bytes or fabricates dangling URIs when the host endpoint is unconfigured.
func NewHostVFSMediaSink(cfg HostVFSSinkConfig) MediaTransferSink {
	hc := newVFSHTTPClient(cfg.HTTPClient)
	defaultEndpoint := strings.TrimSpace(cfg.Endpoint)
	defaultToken := strings.TrimSpace(cfg.Token)

	return func(ctx context.Context, meta MediaSinkMeta, body io.Reader) (string, error) {
		rawTarget := strings.TrimSpace(meta.UploadURL)
		if rawTarget == "" {
			rawTarget = defaultEndpoint
		}
		if rawTarget == "" {
			return "", ErrMediaSinkUnconfigured
		}
		targetURL, err := resolveVFSUploadURL(rawTarget, meta)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, body)
		if err != nil {
			return "", fmt.Errorf("build host VFS upload request: %w", err)
		}
		mimeType := strings.TrimSpace(meta.MimeType)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		req.Header.Set("Content-Type", mimeType)
		req.Header.Set("X-FDBase-Space-Slug", strings.TrimSpace(meta.SpaceSlug))
		req.Header.Set("X-FDBase-File-Token", strings.TrimSpace(meta.FileToken))
		req.Header.Set("X-FDBase-Filename", sanitizeAttachmentFilename(meta.Filename))
		if meta.FieldName != "" {
			req.Header.Set("X-FDBase-Field-Name", strings.TrimSpace(meta.FieldName))
		}
		if meta.ETag != "" {
			req.Header.Set("X-Source-ETag", strings.TrimSpace(meta.ETag))
		}
		tok := strings.TrimSpace(meta.UploadToken)
		if tok == "" {
			tok = defaultToken
		}
		if tok != "" {
			req.Header.Set("X-FDBase-Plugin-Token", tok)
		}

		resp, err := hc.Do(req)
		if err != nil {
			return "", fmt.Errorf("host VFS upload failed: %w", err)
		}
		defer resp.Body.Close()

		raw, readErr := readBoundedBody(resp.Body, 1<<20)
		if readErr != nil {
			return "", fmt.Errorf("read host VFS upload response: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("host VFS upload returned HTTP %d: %s", resp.StatusCode, scrubSecrets(string(raw), tok))
		}

		var parsed struct {
			VFSURI  string `json:"vfs_uri"`
			URI     string `json:"uri"`
			RelPath string `json:"rel_path"`
			FileID  string `json:"file_id"`
			ID      string `json:"id"`
			SHA256  string `json:"sha256"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return "", fmt.Errorf("decode host VFS upload response: %w", err)
		}
		if u := strings.TrimSpace(parsed.VFSURI); u != "" {
			return u, nil
		}
		if u := strings.TrimSpace(parsed.URI); u != "" {
			return u, nil
		}
		sp := strings.TrimSpace(meta.SpaceSlug)
		if sp == "" {
			sp = "default"
		}
		if rp := strings.TrimLeft(strings.TrimSpace(parsed.RelPath), "/"); rp != "" {
			return fmt.Sprintf("fdb://%s/vfs/file/%s", sp, rp), nil
		}
		if fid := strings.TrimSpace(parsed.FileID); fid != "" {
			return fmt.Sprintf("fdb://%s/vfs/file/%s", sp, fid), nil
		}
		if id := strings.TrimSpace(parsed.ID); id != "" {
			return fmt.Sprintf("fdb://%s/vfs/file/%s", sp, id), nil
		}
		if sum := strings.TrimSpace(parsed.SHA256); sum != "" {
			return fmt.Sprintf("fdb://%s/vfs/file/%s", sp, sum), nil
		}
		return "", errors.New("host VFS upload response missing vfs_uri, rel_path, file_id, or sha256")
	}
}

func resolveVFSUploadURL(rawEndpoint string, meta MediaSinkMeta) (string, error) {
	cleaned, err := validateVFSUploadURL(rawEndpoint)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return "", err
	}
	// If configured as a bare host origin without a path, target the standard /api/v1/ext/vfs-stream path.
	if u.Path == "" || u.Path == "/" {
		u.Path = "/api/v1/ext/vfs-stream"
	}
	// Substitute optional path template placeholders safely.
	if strings.Contains(u.Path, "{space}") || strings.Contains(u.Path, "{file_token}") {
		u.Path = strings.ReplaceAll(u.Path, "{space}", url.PathEscape(strings.TrimSpace(meta.SpaceSlug)))
		u.Path = strings.ReplaceAll(u.Path, "{file_token}", url.PathEscape(strings.TrimSpace(meta.FileToken)))
	}
	return u.String(), nil
}

func mediaDedupKey(spaceSlug, fileToken string) string {
	sp := strings.TrimSpace(spaceSlug)
	if sp == "" {
		sp = "default"
	}
	return sp + "\x00" + strings.TrimSpace(fileToken)
}

// MediaTransferSink receives streamed attachment bytes and returns the persisted VFS/BlobStore URI.
type MediaTransferSink func(ctx context.Context, meta MediaSinkMeta, body io.Reader) (vfsURI string, err error)

// MediaTransferResult holds the normalized, safe metadata for a transferred Feishu attachment.
// Expiring 2h tmp_url values are never stored or returned.
type MediaTransferResult struct {
	FieldName string `json:"field_name"`
	FileToken string `json:"file_token"`
	Name      string `json:"name"`
	MimeType  string `json:"mime_type,omitempty"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256,omitempty"`
	ETag      string `json:"etag,omitempty"`
	VFSURI    string `json:"vfs_uri,omitempty"`
	DedupeHit bool   `json:"dedupe_hit,omitempty"`
	Skipped   bool   `json:"skipped,omitempty"`
}

// MediaTransferWarning captures non-fatal structured sync alerts (e.g. quota exceeded).
type MediaTransferWarning struct {
	FieldName   string `json:"field_name"`
	FileToken   string `json:"file_token"`
	Name        string `json:"name"`
	Reason      string `json:"reason"`
	LimitBytes  int64  `json:"limit_bytes,omitempty"`
	ActualBytes int64  `json:"actual_bytes,omitempty"`
	Message     string `json:"message"`
}

type cachedMediaEntry struct {
	etag      string
	sha256    string
	sizeBytes int64
	vfsURI    string
	mimeType  string
}

func (c *Connector) effectiveMaxMediaBytes(cfg map[string]any) int64 {
	limit := c.cfg.MaxMediaSizeBytes
	if limit <= 0 {
		limit = defaultMaxMediaSizeBytes
	}
	if cfg != nil {
		if raw, ok := cfg["max_media_size_bytes"]; ok {
			if v, okInt := toInt64(raw); okInt && v >= 1024 {
				limit = v
			}
		}
	}
	return limit
}

// DownloadMediaBatch streams Feishu Bitable attachments via `drive/v1/medias/{file_token}/download`
// (forwarding optional advanced-permission `extra` parameter), enforces per-file size quota and
// the connector-wide concurrency cap (`maxConcurrentMediaDownloads = 4`), deduplicates by
// `(file_token, etag)`, and records structured warnings when files exceed quota without aborting sync.
func (c *Connector) DownloadMediaBatch(
	ctx context.Context,
	spaceSlug, baseURL, bearerToken string,
	items []FeishuAttachmentItem,
	maxBytes int64,
	secrets ...string,
) ([]MediaTransferResult, []MediaTransferWarning, error) {
	if len(items) == 0 {
		return nil, nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxMediaSizeBytes
	}
	allSecrets := append([]string{bearerToken}, secrets...)

	results := make([]MediaTransferResult, len(items))
	var (
		warnMu   sync.Mutex
		warnings []MediaTransferWarning
		errOnce  sync.Once
		firstErr error
		wg       sync.WaitGroup
	)
	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for i, item := range items {
		if dlCtx.Err() != nil {
			break
		}
		select {
		case c.mediaSem <- struct{}{}:
		case <-dlCtx.Done():
			break
		}
		wg.Add(1)
		go func(idx int, att FeishuAttachmentItem) {
			defer wg.Done()
			defer func() { <-c.mediaSem }()

			res, warn, err := c.downloadSingleMedia(dlCtx, spaceSlug, baseURL, bearerToken, att, maxBytes, allSecrets...)
			if err != nil {
				errOnce.Do(func() {
					firstErr = err
					cancel()
				})
				return
			}
			results[idx] = res
			if warn != nil {
				warnMu.Lock()
				warnings = append(warnings, *warn)
				warnMu.Unlock()
			}
		}(i, item)
	}
	wg.Wait()

	if firstErr != nil {
		return nil, warnings, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, warnings, err
	}
	return results, warnings, nil
}

func (c *Connector) downloadSingleMedia(
	ctx context.Context,
	spaceSlug, baseURL, bearerToken string,
	item FeishuAttachmentItem,
	maxBytes int64,
	secrets ...string,
) (MediaTransferResult, *MediaTransferWarning, error) {
	safeName := sanitizeAttachmentFilename(item.Name)
	baseRes := MediaTransferResult{
		FieldName: item.FieldName,
		FileToken: item.FileToken,
		Name:      safeName,
		MimeType:  item.MimeType,
		SizeBytes: item.SizeBytes,
	}

	// Pre-flight quota check against declared size before opening the stream.
	if item.SizeBytes > maxBytes {
		baseRes.Skipped = true
		return baseRes, &MediaTransferWarning{
			FieldName:   item.FieldName,
			FileToken:   item.FileToken,
			Name:        safeName,
			Reason:      "quota_exceeded",
			LimitBytes:  maxBytes,
			ActualBytes: item.SizeBytes,
			Message:     fmt.Sprintf("attachment %q (%d bytes) exceeds per-file quota of %d bytes", safeName, item.SizeBytes, maxBytes),
		}, nil
	}

	// Check dedupe cache scoped by (spaceSlug, file_token) to prevent cross-space URI bleed.
	dedupKey := mediaDedupKey(spaceSlug, item.FileToken)
	c.mediaMu.Lock()
	cached, hasCached := c.mediaDedup[dedupKey]
	c.mediaMu.Unlock()
	if hasCached && cached.sha256 != "" && cached.vfsURI != "" && (item.SizeBytes == 0 || cached.sizeBytes == item.SizeBytes) {
		baseRes.SizeBytes = cached.sizeBytes
		baseRes.SHA256 = cached.sha256
		baseRes.ETag = cached.etag
		baseRes.VFSURI = cached.vfsURI
		if baseRes.MimeType == "" {
			baseRes.MimeType = cached.mimeType
		}
		baseRes.DedupeHit = true
		return baseRes, nil, nil
	}

	// Never discard attachment bytes or fabricate a dangling VFS URI when MediaSink is unconfigured.
	if c.cfg.MediaSink == nil {
		baseRes.Skipped = true
		return baseRes, &MediaTransferWarning{
			FieldName:   item.FieldName,
			FileToken:   item.FileToken,
			Name:        safeName,
			Reason:      "media_sink_unconfigured",
			ActualBytes: item.SizeBytes,
			Message:     fmt.Sprintf("attachment %q skipped: host VFS media sink is not configured", safeName),
		}, nil
	}

	dlURL := fmt.Sprintf("%s/open-apis/drive/v1/medias/%s/download", baseURL, url.PathEscape(item.FileToken))
	if extra := strings.TrimSpace(item.Extra); extra != "" {
		// Unescape first so already-encoded extra query values are not double-encoded.
		if decoded, err := url.QueryUnescape(extra); err == nil {
			extra = decoded
		}
		q := url.Values{}
		q.Set("extra", extra)
		dlURL += "?" + q.Encode()
	}

	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		if hasCached && cached.etag != "" {
			req.Header.Set("If-None-Match", cached.etag)
		}
		return req, nil
	}

	resp, err := c.doFeishuStream(ctx, bucketMedia, makeReq, secrets...)
	if err != nil {
		return baseRes, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && hasCached {
		baseRes.SizeBytes = cached.sizeBytes
		baseRes.SHA256 = cached.sha256
		baseRes.ETag = cached.etag
		baseRes.VFSURI = cached.vfsURI
		if baseRes.MimeType == "" {
			baseRes.MimeType = cached.mimeType
		}
		baseRes.DedupeHit = true
		return baseRes, nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return baseRes, nil, fmt.Errorf("feishu media download HTTP %d for file_token %s", resp.StatusCode, item.FileToken)
	}

	// Secondary quota check against HTTP Content-Length header.
	if resp.ContentLength > maxBytes {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		baseRes.Skipped = true
		baseRes.SizeBytes = resp.ContentLength
		return baseRes, &MediaTransferWarning{
			FieldName:   item.FieldName,
			FileToken:   item.FileToken,
			Name:        safeName,
			Reason:      "quota_exceeded",
			LimitBytes:  maxBytes,
			ActualBytes: resp.ContentLength,
			Message:     fmt.Sprintf("attachment %q Content-Length (%d bytes) exceeds per-file quota of %d bytes", safeName, resp.ContentLength, maxBytes),
		}, nil
	}

	mimeType := item.MimeType
	if mimeType == "" {
		mimeType = strings.TrimSpace(resp.Header.Get("Content-Type"))
	}
	etag := strings.TrimSpace(resp.Header.Get("ETag"))

	hasher := sha256.New()
	limited := &quotaCountingReader{
		r:        io.LimitReader(resp.Body, maxBytes+1),
		hasher:   hasher,
		maxBytes: maxBytes,
	}

	uploadURL, uploadToken := mediaUploadTargetFromContext(ctx)
	vfsURI, err := c.cfg.MediaSink(ctx, MediaSinkMeta{
		SpaceSlug:   spaceSlug,
		FileToken:   item.FileToken,
		FieldName:   item.FieldName,
		Filename:    safeName,
		MimeType:    mimeType,
		ETag:        etag,
		UploadURL:   uploadURL,
		UploadToken: uploadToken,
	}, limited)
	if err != nil {
		if errors.Is(err, errMediaQuotaExceeded) {
			baseRes.Skipped = true
			baseRes.SizeBytes = limited.total
			return baseRes, &MediaTransferWarning{
				FieldName:   item.FieldName,
				FileToken:   item.FileToken,
				Name:        safeName,
				Reason:      "quota_exceeded",
				LimitBytes:  maxBytes,
				ActualBytes: limited.total,
				Message:     fmt.Sprintf("attachment %q stream exceeded per-file quota of %d bytes", safeName, maxBytes),
			}, nil
		}
		if errors.Is(err, ErrMediaSinkUnconfigured) {
			return baseRes, nil, ErrMediaSinkUnconfigured
		}
		return baseRes, nil, errors.New(scrubSecrets(err.Error(), secrets...))
	}
	// Drain any remaining bytes so SHA-256 and quota accounting are exact when the sink consumed a prefix.
	if _, drainErr := io.Copy(io.Discard, limited); drainErr != nil {
		if errors.Is(drainErr, errMediaQuotaExceeded) {
			baseRes.Skipped = true
			baseRes.SizeBytes = limited.total
			return baseRes, &MediaTransferWarning{
				FieldName:   item.FieldName,
				FileToken:   item.FileToken,
				Name:        safeName,
				Reason:      "quota_exceeded",
				LimitBytes:  maxBytes,
				ActualBytes: limited.total,
				Message:     fmt.Sprintf("attachment %q stream exceeded per-file quota of %d bytes", safeName, maxBytes),
			}, nil
		}
		return baseRes, nil, errors.New(scrubSecrets(drainErr.Error(), secrets...))
	}

	vfsURI = strings.TrimSpace(vfsURI)
	if vfsURI == "" {
		return baseRes, nil, errors.New("media sink returned empty vfs_uri; refusing to fabricate dangling VFS URI")
	}
	sumHex := hex.EncodeToString(hasher.Sum(nil))

	c.mediaMu.Lock()
	if c.mediaDedup == nil {
		c.mediaDedup = make(map[string]cachedMediaEntry)
	}
	if len(c.mediaDedup) >= maxMediaDedupEntries {
		clear(c.mediaDedup)
	}
	c.mediaDedup[dedupKey] = cachedMediaEntry{
		etag:      etag,
		sha256:    sumHex,
		sizeBytes: limited.total,
		vfsURI:    vfsURI,
		mimeType:  mimeType,
	}
	c.mediaMu.Unlock()

	baseRes.SizeBytes = limited.total
	baseRes.SHA256 = sumHex
	baseRes.ETag = etag
	baseRes.MimeType = mimeType
	baseRes.VFSURI = vfsURI
	return baseRes, nil, nil
}

var errMediaQuotaExceeded = errors.New("media stream exceeded per-file quota")

type quotaCountingReader struct {
	r        io.Reader
	hasher   io.Writer
	maxBytes int64
	total    int64
}

func (q *quotaCountingReader) Read(p []byte) (int, error) {
	n, err := q.r.Read(p)
	if n > 0 {
		q.total += int64(n)
		if q.total > q.maxBytes {
			return 0, errMediaQuotaExceeded
		}
		if q.hasher != nil {
			_, _ = q.hasher.Write(p[:n])
		}
	}
	return n, err
}

// UploadMedia performs stage-1 attachment upload to Feishu Drive (`drive/v1/medias/upload_all`)
// with `parent_type=bitable_file` and `parent_node={app_token}` and returns the issued `file_token`.
func (c *Connector) UploadMedia(
	ctx context.Context,
	baseURL, bearerToken, appToken, filename, contentType string,
	payload []byte,
	maxBytes int64,
	secrets ...string,
) (string, error) {
	if strings.TrimSpace(appToken) == "" {
		return "", errors.New("upload media requires non-empty app_token")
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxMediaSizeBytes
	}
	if int64(len(payload)) > maxBytes {
		return "", fmt.Errorf("upload payload %q (%d bytes) exceeds max media quota (%d bytes)", filename, len(payload), maxBytes)
	}

	safeName := sanitizeAttachmentFilename(filename)
	var bodyBuf bytes.Buffer
	mw := multipart.NewWriter(&bodyBuf)

	if err := mw.WriteField("file_name", safeName); err != nil {
		return "", err
	}
	if err := mw.WriteField("parent_type", "bitable_file"); err != nil {
		return "", err
	}
	if err := mw.WriteField("parent_node", strings.TrimSpace(appToken)); err != nil {
		return "", err
	}
	if err := mw.WriteField("size", strconv.Itoa(len(payload))); err != nil {
		return "", err
	}

	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, strings.ReplaceAll(safeName, `"`, "")))
	if strings.TrimSpace(contentType) != "" {
		hdr.Set("Content-Type", strings.TrimSpace(contentType))
	} else {
		hdr.Set("Content-Type", "application/octet-stream")
	}
	fw, err := mw.CreatePart(hdr)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(payload); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	targetURL := baseURL + "/open-apis/drive/v1/medias/upload_all"
	formContentType := mw.FormDataContentType()
	rawBody := bodyBuf.Bytes()
	allSecrets := append([]string{bearerToken}, secrets...)

	makeReq := func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(rawBody))
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		req.Header.Set("Content-Type", formContentType)
		return req, nil
	}

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			FileToken string `json:"file_token"`
		} `json:"data"`
	}
	if _, _, err := c.doFeishuJSON(ctx, bucketMedia, makeReq, &resp, allSecrets...); err != nil {
		return "", err
	}
	if resp.Code != 0 {
		return "", fmt.Errorf("feishu upload_all error code=%d: %s", resp.Code, scrubSecrets(resp.Msg, allSecrets...))
	}
	tok := strings.TrimSpace(resp.Data.FileToken)
	if tok == "" {
		return "", errors.New("feishu upload_all returned empty file_token")
	}
	return tok, nil
}

// attachMediaResults merges transferred media metadata back into the normalized record fields
// without leaking tmp_url, and attaches any structured warnings under _media_warnings.
func attachMediaResults(fields map[string]any, results []MediaTransferResult, warnings []MediaTransferWarning) {
	if len(results) > 0 {
		byField := make(map[string][]map[string]any)
		for _, r := range results {
			if r.Skipped {
				continue
			}
			entry := map[string]any{
				"file_token": r.FileToken,
				"name":       r.Name,
				"mime_type":  r.MimeType,
				"size_bytes": r.SizeBytes,
				"sha256":     r.SHA256,
				"vfs_uri":    r.VFSURI,
			}
			if r.ETag != "" {
				entry["etag"] = r.ETag
			}
			byField[r.FieldName] = append(byField[r.FieldName], entry)
		}
		for fieldName, refs := range byField {
			fields[fieldName] = refs
		}
		// Ensure skipped-only attachment fields do not retain stale raw entries without VFS URI.
		for _, r := range results {
			if r.Skipped {
				if _, exists := byField[r.FieldName]; !exists {
					fields[r.FieldName] = []map[string]any{}
				}
			}
		}
	}
	if len(warnings) > 0 {
		raw, _ := json.Marshal(warnings)
		var out []any
		_ = json.Unmarshal(raw, &out)
		fields["_media_warnings"] = out
	}
}
