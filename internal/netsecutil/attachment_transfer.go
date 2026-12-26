package netsecutil

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// TransferAuthenticatedAttachment downloads an attachment from upstreamURL using downloadClient
// and the connector's own credentials (authHeader / extraHeaders), streams the bytes directly
// into the origin-pinned FDBase host VFS/CAS endpoint via vfsClient, and returns a validated
// extsdk.ConnectorAttachmentRef carrying the host-confirmed fdb:// URI, SHA-256, and byte size.
func TransferAuthenticatedAttachment(
	ctx context.Context,
	downloadClient *http.Client,
	vfsClient *VFSStreamClient,
	upstreamURL string,
	authHeader string,
	extraHeaders map[string]string,
	meta AttachmentUploadMeta,
	maxBytes int64,
	secrets ...string,
) (*extsdk.ConnectorAttachmentRef, error) {
	if vfsClient == nil || vfsClient.PinnedOrigin() == "" {
		return nil, ErrVFSOriginUnconfigured
	}
	if strings.TrimSpace(upstreamURL) == "" {
		return nil, errors.New("upstream attachment URL is empty")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxVFSBytes
	}

	allSecrets := make([]string, 0, len(secrets)+2)
	allSecrets = append(allSecrets, secrets...)
	if ah := strings.TrimSpace(authHeader); ah != "" {
		allSecrets = append(allSecrets, ah)
		if parts := strings.SplitN(ah, " ", 2); len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
			allSecrets = append(allSecrets, strings.TrimSpace(parts[1]))
		}
	}

	makeReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamURL, nil)
		if err != nil {
			return nil, err
		}
		if ah := strings.TrimSpace(authHeader); ah != "" {
			req.Header.Set("Authorization", ah)
		}
		for k, v := range extraHeaders {
			if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
				req.Header.Set(k, v)
			}
		}
		return req, nil
	}

	resp, err := DoWithRateLimitRetry(ctx, downloadClient, makeReq, allSecrets...)
	if err != nil {
		return nil, fmt.Errorf("download upstream attachment: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("upstream attachment download returned HTTP %d: %s", resp.StatusCode, ScrubSecrets(string(snippet), allSecrets...))
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("upstream attachment Content-Length %d exceeds max %d bytes", resp.ContentLength, maxBytes)
	}

	if strings.TrimSpace(meta.MimeType) == "" {
		if ct := strings.TrimSpace(resp.Header.Get("Content-Type")); ct != "" {
			if idx := strings.IndexByte(ct, ';'); idx > 0 {
				ct = strings.TrimSpace(ct[:idx])
			}
			meta.MimeType = ct
		}
	}
	if strings.TrimSpace(meta.ETag) == "" {
		meta.ETag = strings.TrimSpace(resp.Header.Get("ETag"))
	}

	upRes, err := vfsClient.UploadAttachment(ctx, meta, resp.Body, maxBytes)
	if err != nil {
		return nil, err
	}

	ref := &extsdk.ConnectorAttachmentRef{
		URI:       upRes.VFSURI,
		Filename:  sanitizeFilenameHeader(meta.Filename),
		MimeType:  meta.MimeType,
		SizeBytes: upRes.SizeBytes,
		SHA256:    upRes.SHA256,
	}
	if err := ref.Validate(); err != nil {
		return nil, fmt.Errorf("invalid transferred attachment ref: %w", err)
	}
	return ref, nil
}
