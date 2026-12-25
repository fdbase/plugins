package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxWOPIFileBytes     int64 = 100 << 20 // 100 MiB streaming ceiling
	maxUpstreamReplyBytes int64 = 64 << 10
)

// WOPICheckFileInfoResponse is the standard MS-WOPI CheckFileInfo JSON payload.
type WOPICheckFileInfoResponse struct {
	BaseFileName               string `json:"BaseFileName"`
	OwnerId                    string `json:"OwnerId"`
	Size                       int64  `json:"Size"`
	UserId                     string `json:"UserId"`
	Version                    string `json:"Version"`
	UserFriendlyName           string `json:"UserFriendlyName,omitempty"`
	UserCanWrite               bool   `json:"UserCanWrite"`
	ReadOnly                   bool   `json:"ReadOnly"`
	SupportsLocks              bool   `json:"SupportsLocks"`
	SupportsGetLock            bool   `json:"SupportsGetLock"`
	SupportsUpdate             bool   `json:"SupportsUpdate"`
	SupportsExtendedLockLength bool   `json:"SupportsExtendedLockLength"`
	UserCanNotWriteRelative    bool   `json:"UserCanNotWriteRelative"`
	LastModifiedTime           string `json:"LastModifiedTime,omitempty"`
}

// WOPIHost serves standard MS-WOPI endpoints for Collabora Online and ONLYOFFICE.
type WOPIHost struct {
	signer            *TokenSigner
	sessions          *SessionStore
	locks             *LockManager
	fileStates        *FileStateStore
	httpClient        *http.Client
	fdbaseInternalURL string
	defaultToken      string
	engineKind        string
	allowEdit         atomic.Bool
	maxFileBytes      int64
}

type WOPIHostConfig struct {
	Signer            *TokenSigner
	Sessions          *SessionStore
	Locks             *LockManager
	FileStates        *FileStateStore
	HTTPClient        *http.Client
	FDBaseInternalURL string
	DefaultToken      string
	EngineKind        string
	AllowEdit         bool
	MaxFileBytes      int64
}

func NewWOPIHost(cfg WOPIHostConfig) *WOPIHost {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	locks := cfg.Locks
	if locks == nil {
		locks = NewLockManager(DefaultLockTTL, nil)
	}
	states := cfg.FileStates
	if states == nil {
		states = NewFileStateStore()
	}
	sessions := cfg.Sessions
	if sessions == nil {
		sessions = NewSessionStore(nil)
	}
	maxBytes := cfg.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = maxWOPIFileBytes
	}
	h := &WOPIHost{
		signer:            cfg.Signer,
		sessions:          sessions,
		locks:             locks,
		fileStates:        states,
		httpClient:        hc,
		fdbaseInternalURL: strings.TrimRight(strings.TrimSpace(cfg.FDBaseInternalURL), "/"),
		defaultToken:      strings.TrimSpace(cfg.DefaultToken),
		engineKind:        cfg.EngineKind,
		maxFileBytes:      maxBytes,
	}
	h.allowEdit.Store(cfg.AllowEdit)
	return h
}

func (h *WOPIHost) SetAllowEdit(v bool) { h.allowEdit.Store(v) }
func (h *WOPIHost) AllowEdit() bool     { return h.allowEdit.Load() }

// ServeHTTP dispatches /healthz and /wopi/files/{id}[/contents].
func (h *WOPIHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":       "ok",
			"engine_kind":  h.engineKind,
			"allow_edit":   h.AllowEdit(),
			"active_locks": h.locks.ActiveCount(),
		})
		return
	}

	fileID, isContents, ok := parseWOPIFilePath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}

	claims, err := h.authenticate(r, fileID)
	if err != nil {
		// Never include raw token values in HTTP responses or logs.
		status := http.StatusUnauthorized
		if errors.Is(err, ErrTokenFileMismatch) {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	switch {
	case !isContents && r.Method == http.MethodGet:
		h.handleCheckFileInfo(w, r, fileID, claims)
	case isContents && r.Method == http.MethodGet:
		h.handleGetFile(w, r, fileID, claims)
	case !isContents && r.Method == http.MethodPost:
		h.handleLockOps(w, r, fileID, claims)
	case isContents && r.Method == http.MethodPost:
		h.handlePutFile(w, r, fileID, claims)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func parseWOPIFilePath(rawPath string) (fileID string, isContents bool, ok bool) {
	const prefix = "/wopi/files/"
	if !strings.HasPrefix(rawPath, prefix) {
		return "", false, false
	}
	rest := strings.TrimPrefix(rawPath, prefix)
	if strings.HasSuffix(rest, "/contents") {
		isContents = true
		rest = strings.TrimSuffix(rest, "/contents")
	}
	rest = strings.Trim(rest, "/")
	if rest == "" || strings.Contains(rest, "..") || strings.ContainsAny(rest, "\x00\r\n") {
		return "", false, false
	}
	return rest, isContents, true
}

func (h *WOPIHost) authenticate(r *http.Request, fileID string) (WOPITokenClaims, error) {
	if h.signer == nil {
		return WOPITokenClaims{}, errors.New("wopi token signer not configured")
	}
	tok := extractWOPIToken(r)
	return h.signer.Verify(tok, fileID)
}

func (h *WOPIHost) effectiveCanWrite(claims WOPITokenClaims) bool {
	return claims.CanWrite && h.AllowEdit()
}

func (h *WOPIHost) resolveStreamTarget(claims WOPITokenClaims) (streamURL, pluginToken string, err error) {
	if claims.SessionID != "" {
		if sess, ok := h.sessions.Get(claims.SessionID); ok {
			streamURL = strings.TrimSpace(sess.VFSStreamURL)
			pluginToken = strings.TrimSpace(sess.PluginToken)
		}
	}
	if streamURL == "" && claims.VFSTicket != "" && h.fdbaseInternalURL != "" {
		streamURL = h.fdbaseInternalURL + "/api/v1/ext/vfs-stream/" + url.PathEscape(claims.VFSTicket)
	}
	if pluginToken == "" {
		pluginToken = h.defaultToken
	}
	if streamURL == "" {
		return "", "", errors.New("vfs stream target unavailable or session expired")
	}
	u, parseErr := url.Parse(streamURL)
	if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", "", errors.New("invalid vfs stream url")
	}
	return streamURL, pluginToken, nil
}

func (h *WOPIHost) currentFileMeta(fileID string, claims WOPITokenClaims) FileMetaState {
	if st, ok := h.fileStates.Get(fileID); ok {
		return st
	}
	ver := claims.Version
	if ver == "" {
		ver = claims.SHA256
	}
	if ver == "" {
		ver = "1"
	}
	return FileMetaState{
		SHA256:  claims.SHA256,
		Version: ver,
		Size:    claims.Size,
	}
}

func (h *WOPIHost) handleCheckFileInfo(w http.ResponseWriter, _ *http.Request, fileID string, claims WOPITokenClaims) {
	meta := h.currentFileMeta(fileID, claims)
	baseName := strings.TrimSpace(claims.FileName)
	if baseName == "" {
		baseName = path.Base(fileID)
	} else {
		baseName = path.Base(baseName)
	}
	canWrite := h.effectiveCanWrite(claims)
	userName := strings.TrimSpace(claims.UserName)
	if userName == "" {
		userName = claims.UserID
	}

	resp := WOPICheckFileInfoResponse{
		BaseFileName:               baseName,
		OwnerId:                    claims.UserID,
		Size:                       meta.Size,
		UserId:                     claims.UserID,
		Version:                    meta.Version,
		UserFriendlyName:           userName,
		UserCanWrite:               canWrite,
		ReadOnly:                   !canWrite,
		SupportsLocks:              true,
		SupportsGetLock:            true,
		SupportsUpdate:             true,
		SupportsExtendedLockLength: true,
		UserCanNotWriteRelative:    true,
	}
	if !meta.LastModified.IsZero() {
		resp.LastModifiedTime = meta.LastModified.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *WOPIHost) handleGetFile(w http.ResponseWriter, r *http.Request, fileID string, claims WOPITokenClaims) {
	streamURL, pluginToken, err := h.resolveStreamTarget(claims)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, streamURL, nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to construct upstream stream request"})
		return
	}
	if pluginToken != "" {
		upReq.Header.Set("X-FDBase-Plugin-Token", pluginToken)
	}

	upResp, err := h.httpClient.Do(upReq)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream vfs-stream unavailable"})
		return
	}
	defer upResp.Body.Close()

	if upResp.StatusCode == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	if upResp.StatusCode == http.StatusUnauthorized || upResp.StatusCode == http.StatusForbidden {
		writeJSON(w, upResp.StatusCode, map[string]string{"error": "upstream vfs-stream access denied"})
		return
	}
	if upResp.StatusCode != http.StatusOK {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("upstream vfs-stream returned %d", upResp.StatusCode)})
		return
	}

	meta := h.currentFileMeta(fileID, claims)
	if meta.Version != "" {
		w.Header().Set("X-WOPI-ItemVersion", meta.Version)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if upResp.ContentLength >= 0 && upResp.ContentLength <= h.maxFileBytes {
		w.Header().Set("Content-Length", strconv.FormatInt(upResp.ContentLength, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, io.LimitReader(upResp.Body, h.maxFileBytes))
}

func (h *WOPIHost) handleLockOps(w http.ResponseWriter, r *http.Request, fileID string, claims WOPITokenClaims) {
	override := strings.ToUpper(strings.TrimSpace(r.Header.Get("X-WOPI-Override")))
	lockID := r.Header.Get("X-WOPI-Lock")
	oldLockID := r.Header.Get("X-WOPI-OldLock")

	switch override {
	case "GET_LOCK":
		cur := h.locks.GetLock(fileID)
		w.Header().Set("X-WOPI-Lock", cur)
		w.WriteHeader(http.StatusOK)
		return

	case "LOCK", "REFRESH_LOCK", "UNLOCK", "UNLOCK_AND_RELOCK":
		if !h.effectiveCanWrite(claims) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "read-only session cannot mutate file lock"})
			return
		}
	default:
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": fmt.Sprintf("unsupported X-WOPI-Override %q", override)})
		return
	}

	var (
		outcome LockOutcome
		err     error
	)
	switch override {
	case "LOCK":
		// Per MS-WOPI: X-WOPI-Override: LOCK with non-empty X-WOPI-OldLock performs UNLOCK_AND_RELOCK.
		if oldLockID != "" {
			outcome, err = h.locks.UnlockAndRelock(fileID, oldLockID, lockID)
		} else {
			outcome, err = h.locks.Lock(fileID, lockID)
		}
	case "UNLOCK_AND_RELOCK":
		outcome, err = h.locks.UnlockAndRelock(fileID, oldLockID, lockID)
	case "REFRESH_LOCK":
		outcome, err = h.locks.RefreshLock(fileID, lockID)
	case "UNLOCK":
		outcome, err = h.locks.Unlock(fileID, lockID)
	}

	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if outcome.Conflict {
		w.Header().Set("X-WOPI-Lock", outcome.CurrentLock)
		if outcome.Reason != "" {
			w.Header().Set("X-WOPI-LockFailureReason", outcome.Reason)
		}
		w.WriteHeader(http.StatusConflict)
		return
	}
	if override == "UNLOCK" {
		w.Header().Set("X-WOPI-Lock", "")
	} else {
		w.Header().Set("X-WOPI-Lock", outcome.CurrentLock)
	}
	meta := h.currentFileMeta(fileID, claims)
	if meta.Version != "" {
		w.Header().Set("X-WOPI-ItemVersion", meta.Version)
	}
	w.WriteHeader(http.StatusOK)
}

type countingHashReader struct {
	r     io.Reader
	hash  io.Writer
	count int64
	limit int64
	over  bool
}

func (c *countingHashReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.count += int64(n)
		if c.limit > 0 && c.count > c.limit {
			c.over = true
			return 0, errors.New("file size exceeds maximum allowed limit")
		}
		_, _ = c.hash.Write(p[:n])
	}
	return n, err
}

func (h *WOPIHost) handlePutFile(w http.ResponseWriter, r *http.Request, fileID string, claims WOPITokenClaims) {
	if !h.effectiveCanWrite(claims) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "write-back disabled or read-only session"})
		return
	}

	lockID := r.Header.Get("X-WOPI-Lock")
	outcome := h.locks.VerifyForPut(fileID, lockID)
	if outcome.Conflict {
		w.Header().Set("X-WOPI-Lock", outcome.CurrentLock)
		if outcome.Reason != "" {
			w.Header().Set("X-WOPI-LockFailureReason", outcome.Reason)
		}
		w.WriteHeader(http.StatusConflict)
		return
	}

	if r.ContentLength > h.maxFileBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "uploaded file exceeds size limit"})
		return
	}

	streamURL, pluginToken, err := h.resolveStreamTarget(claims)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	meta := h.currentFileMeta(fileID, claims)
	hasher := sha256.New()
	counter := &countingHashReader{
		r:     r.Body,
		hash:  hasher,
		limit: h.maxFileBytes,
	}

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPut, streamURL, counter)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to construct upstream PUT request"})
		return
	}
	if r.ContentLength >= 0 {
		upReq.ContentLength = r.ContentLength
	}
	upReq.Header.Set("Content-Type", "application/octet-stream")
	if pluginToken != "" {
		upReq.Header.Set("X-FDBase-Plugin-Token", pluginToken)
	}
	if meta.SHA256 != "" {
		upReq.Header.Set("X-Expected-SHA256", meta.SHA256)
		upReq.Header.Set("If-Match", `"`+meta.SHA256+`"`)
	}

	upResp, err := h.httpClient.Do(upReq)
	if err != nil {
		if counter.over {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "uploaded file exceeds size limit"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream vfs-stream write failed"})
		return
	}
	defer upResp.Body.Close()

	upBody, _ := io.ReadAll(io.LimitReader(upResp.Body, maxUpstreamReplyBytes))
	if upResp.StatusCode == http.StatusConflict || upResp.StatusCode == http.StatusPreconditionFailed {
		w.Header().Set("X-WOPI-Lock", h.locks.GetLock(fileID))
		w.Header().Set("X-WOPI-LockFailureReason", "upstream optimistic lock conflict (SHA-256 mismatch)")
		w.WriteHeader(http.StatusConflict)
		return
	}
	if upResp.StatusCode == http.StatusUnauthorized || upResp.StatusCode == http.StatusForbidden {
		writeJSON(w, upResp.StatusCode, map[string]string{"error": "upstream vfs-stream rejected write"})
		return
	}
	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("upstream vfs-stream write returned %d", upResp.StatusCode)})
		return
	}

	newSHA := hex.EncodeToString(hasher.Sum(nil))
	newSize := counter.count
	newVersion := newSHA

	// Respect authoritative upstream sha256/version/size if returned as JSON.
	if len(upBody) > 0 && strings.HasPrefix(strings.TrimSpace(string(upBody)), "{") {
		var reply struct {
			SHA256  string `json:"sha256"`
			Version string `json:"version"`
			Size    int64  `json:"size"`
		}
		if json.Unmarshal(upBody, &reply) == nil {
			if strings.TrimSpace(reply.SHA256) != "" {
				newSHA = strings.TrimSpace(reply.SHA256)
			}
			if strings.TrimSpace(reply.Version) != "" {
				newVersion = strings.TrimSpace(reply.Version)
			} else {
				newVersion = newSHA
			}
			if reply.Size > 0 {
				newSize = reply.Size
			}
		}
	}

	h.fileStates.Update(fileID, FileMetaState{
		SHA256:       newSHA,
		Version:      newVersion,
		Size:         newSize,
		LastModified: time.Now().UTC(),
	})

	w.Header().Set("X-WOPI-ItemVersion", newVersion)
	writeJSON(w, http.StatusOK, map[string]any{
		"Name":    path.Base(claims.FileName),
		"Size":    newSize,
		"Version": newVersion,
		"SHA256":  newSHA,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
