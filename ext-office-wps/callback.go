package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ComputeWPS4Signature calculates the WPS-4 HMAC-SHA256 hex digest for a callback request.
// Canonical string: "WPS-4" + METHOD + REQUEST_URI + CONTENT_TYPE + WPS_DOCS_DATE + SHA256_HEX(body).
func ComputeWPS4Signature(secret, method, requestURI, contentType, docsDate, bodySHA256Hex string) string {
	canonical := "WPS-4" + strings.ToUpper(strings.TrimSpace(method)) + requestURI + contentType + docsDate + strings.ToLower(strings.TrimSpace(bodySHA256Hex))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

// SignWPS4Request attaches Wps-Docs-Date and Authorization: WPS-4 <app_id>:<sig> headers to req.
func SignWPS4Request(req *http.Request, appID, appSecret string, body []byte, now time.Time) {
	dateStr := now.UTC().Format(http.TimeFormat)
	req.Header.Set(headerWPSDocsDate, dateStr)
	bodyHash := ""
	if len(body) > 0 {
		sum := sha256.Sum256(body)
		bodyHash = hex.EncodeToString(sum[:])
	}
	sig := ComputeWPS4Signature(appSecret, req.Method, req.URL.RequestURI(), req.Header.Get("Content-Type"), dateStr, bodyHash)
	req.Header.Set("Authorization", fmt.Sprintf("WPS-4 %s:%s", appID, sig))
}

// VerifyWPS4Request validates the WPS-4 Authorization header, Wps-Docs-Date skew window, and HMAC signature.
func VerifyWPS4Request(req *http.Request, expectedAppID, appSecret, bodySHA256Hex string, now time.Time) error {
	if strings.TrimSpace(expectedAppID) == "" || strings.TrimSpace(appSecret) == "" {
		return errors.New("wps app credentials not configured")
	}
	authHeader := strings.TrimSpace(req.Header.Get("Authorization"))
	if !strings.HasPrefix(authHeader, "WPS-4 ") {
		return errors.New("missing or invalid WPS-4 Authorization header")
	}
	cred := strings.TrimSpace(strings.TrimPrefix(authHeader, "WPS-4 "))
	colonIdx := strings.IndexByte(cred, ':')
	if colonIdx <= 0 || colonIdx == len(cred)-1 {
		return errors.New("malformed WPS-4 Authorization credentials")
	}
	gotAppID := cred[:colonIdx]
	gotSigHex := cred[colonIdx+1:]
	if gotAppID != expectedAppID {
		return errors.New("WPS-4 app_id mismatch")
	}

	docsDate := strings.TrimSpace(req.Header.Get(headerWPSDocsDate))
	if docsDate == "" {
		return errors.New("missing Wps-Docs-Date header")
	}
	parsedDate, err := parseWPSDate(docsDate)
	if err != nil {
		return errors.New("invalid Wps-Docs-Date format")
	}
	skew := now.UTC().Sub(parsedDate.UTC())
	if skew < 0 {
		skew = -skew
	}
	if skew > wpsClockSkewTolerance {
		return errors.New("Wps-Docs-Date outside allowed clock skew window")
	}

	gotSig, err := hex.DecodeString(gotSigHex)
	if err != nil {
		return errors.New("invalid WPS-4 signature hex encoding")
	}
	wantSigHex := ComputeWPS4Signature(appSecret, req.Method, req.URL.RequestURI(), req.Header.Get("Content-Type"), docsDate, bodySHA256Hex)
	wantSig, _ := hex.DecodeString(wantSigHex)
	if !hmac.Equal(gotSig, wantSig) {
		return errors.New("WPS-4 HMAC signature verification failed")
	}
	return nil
}

func parseWPSDate(raw string) (time.Time, error) {
	if t, err := http.ParseTime(raw); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, raw)
}

// Handler returns the HTTP handler exposing /healthz and WPS WebOffice v3 callback endpoints.
func (a *Adapter) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", a.handleHealthz)
	mux.HandleFunc("/v3/3rd/users", a.handleUsers)
	mux.HandleFunc("/v3/3rd/files/", a.handleFilesRouter)
	return mux
}

func (a *Adapter) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"slug":   a.cfg.Slug,
	})
}

func (a *Adapter) authenticateCallback(r *http.Request, expectedFileID, bodySHA256Hex string) (*wpsTokenClaims, resolvedWPSRuntimeConfig, int, string) {
	rc := a.currentRuntimeConfig()
	if err := VerifyWPS4Request(r, rc.AppID, rc.AppSecret, bodySHA256Hex, a.cfg.Now()); err != nil {
		return nil, rc, http.StatusUnauthorized, err.Error()
	}

	rawToken := strings.TrimSpace(r.Header.Get(headerWebofficeToken))
	if rawToken == "" {
		return nil, rc, http.StatusUnauthorized, "missing X-Weboffice-Token header"
	}
	var claims wpsTokenClaims
	if err := verifySignedPayload(rawToken, rc.AppSecret, &claims); err != nil {
		return nil, rc, http.StatusUnauthorized, err.Error()
	}
	if a.cfg.Now().Unix() > claims.Exp {
		return nil, rc, http.StatusUnauthorized, "X-Weboffice-Token expired"
	}
	if expectedFileID != "" && claims.FileID != expectedFileID {
		return nil, rc, http.StatusForbidden, "X-Weboffice-Token file_id mismatch"
	}
	return &claims, rc, http.StatusOK, ""
}

func (a *Adapter) handleFilesRouter(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v3/3rd/files/")
	if rest == "" {
		writeWPSError(w, http.StatusNotFound, 40004, "missing file_id")
		return
	}
	parts := strings.Split(rest, "/")
	fileID, err := url.PathUnescape(parts[0])
	if err != nil || strings.TrimSpace(fileID) == "" || strings.Contains(fileID, "..") {
		writeWPSError(w, http.StatusBadRequest, 40005, "invalid file_id")
		return
	}

	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		a.handleFileInfo(w, r, fileID)
	case len(parts) == 2 && parts[1] == "download" && r.Method == http.MethodGet:
		a.handleFileDownload(w, r, fileID)
	case len(parts) == 2 && parts[1] == "stream" && r.Method == http.MethodGet:
		a.handleFileStream(w, r, fileID)
	case len(parts) == 2 && parts[1] == "permission" && r.Method == http.MethodGet:
		a.handleFilePermission(w, r, fileID)
	case len(parts) == 2 && parts[1] == "upload" && (r.Method == http.MethodPost || r.Method == http.MethodPut):
		a.handleFileUpload(w, r, fileID)
	default:
		writeWPSError(w, http.StatusNotFound, 40004, "unsupported callback route or method")
	}
}

func (a *Adapter) getFileRecord(fileID string) (*wpsFileRecord, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	elem, ok := a.files[fileID]
	if !ok {
		return nil, false
	}
	a.filesLRU.MoveToFront(elem)
	cp := *elem.Value.(*wpsFileLRUEntry).rec
	return &cp, true
}

func (a *Adapter) handleFileInfo(w http.ResponseWriter, r *http.Request, fileID string) {
	if _, _, status, msg := a.authenticateCallback(r, fileID, ""); status != http.StatusOK {
		writeWPSError(w, status, wpsCodeForStatus(status), msg)
		return
	}
	rec, ok := a.getFileRecord(fileID)
	if !ok {
		writeWPSError(w, http.StatusNotFound, 40004, "file not found")
		return
	}
	writeWPSOK(w, map[string]any{
		"id":          rec.ID,
		"name":        rec.Name,
		"version":     rec.Version,
		"size":        rec.Size,
		"create_time": rec.CreateTime,
		"modify_time": rec.ModifyTime,
		"creator_id":  rec.CreatorID,
		"modifier_id": rec.ModifierID,
	})
}

func (a *Adapter) handleFileDownload(w http.ResponseWriter, r *http.Request, fileID string) {
	_, rc, status, msg := a.authenticateCallback(r, fileID, "")
	if status != http.StatusOK {
		writeWPSError(w, status, wpsCodeForStatus(status), msg)
		return
	}
	rec, ok := a.getFileRecord(fileID)
	if !ok {
		writeWPSError(w, http.StatusNotFound, 40004, "file not found")
		return
	}
	ticket, err := signSignedPayload(wpsStreamTicket{
		FileID: rec.ID,
		Exp:    a.cfg.Now().Add(a.cfg.StreamTicketTTL).Unix(),
	}, rc.AppSecret)
	if err != nil {
		writeWPSError(w, http.StatusInternalServerError, 50000, "failed to issue download ticket")
		return
	}

	streamURL := fmt.Sprintf("%s/v3/3rd/files/%s/stream?ticket=%s",
		strings.TrimRight(rc.CallbackBaseURL, "/"),
		url.PathEscape(rec.ID),
		url.QueryEscape(ticket),
	)
	data := map[string]any{
		"url": streamURL,
	}
	if rec.SHA256 != "" {
		data["digest"] = rec.SHA256
		data["digest_type"] = "sha256"
	}
	writeWPSOK(w, data)
}

func (a *Adapter) handleFileStream(w http.ResponseWriter, r *http.Request, fileID string) {
	rc := a.currentRuntimeConfig()
	rawTicket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	var ticket wpsStreamTicket
	if err := verifySignedPayload(rawTicket, rc.AppSecret, &ticket); err != nil {
		writeWPSError(w, http.StatusUnauthorized, 40002, "invalid download ticket")
		return
	}
	if a.cfg.Now().Unix() > ticket.Exp {
		writeWPSError(w, http.StatusUnauthorized, 40002, "download ticket expired")
		return
	}
	if ticket.FileID != fileID {
		writeWPSError(w, http.StatusForbidden, 40003, "download ticket file_id mismatch")
		return
	}

	rec, ok := a.getFileRecord(fileID)
	if !ok {
		writeWPSError(w, http.StatusNotFound, 40004, "file not found")
		return
	}

	vfsReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, rec.VFSStreamURL, nil)
	if err != nil {
		writeWPSError(w, http.StatusBadGateway, 50002, "failed to build VFS download request")
		return
	}
	if rec.PluginToken != "" {
		vfsReq.Header.Set(headerFDBasePluginToken, rec.PluginToken)
	}
	resp, err := a.vfsClient.Do(vfsReq)
	if err != nil {
		writeWPSError(w, http.StatusBadGateway, 50002, scrubSecrets(err.Error(), rc.AppSecret, rec.PluginToken))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		writeWPSError(w, http.StatusBadGateway, 50002, fmt.Sprintf("VFS stream returned HTTP %d", resp.StatusCode))
		return
	}

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": rec.Name}))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, resp.Body)
}

func (a *Adapter) handleFilePermission(w http.ResponseWriter, r *http.Request, fileID string) {
	claims, rc, status, msg := a.authenticateCallback(r, fileID, "")
	if status != http.StatusOK {
		writeWPSError(w, status, wpsCodeForStatus(status), msg)
		return
	}
	if _, ok := a.getFileRecord(fileID); !ok {
		writeWPSError(w, http.StatusNotFound, 40004, "file not found")
		return
	}

	canUpdate := 0
	if claims.CanWrite && rc.AllowEdit {
		canUpdate = 1
	}
	canPrint := 0
	if claims.AllowPrint {
		canPrint = 1
	}
	canExport := 0
	if claims.AllowExport {
		canExport = 1
	}

	data := map[string]any{
		"user_id":  claims.UserID,
		"read":     1,
		"update":   canUpdate,
		"download": canExport,
		"rename":   0,
		"history":  0,
		"copy":     canExport,
		"print":    canPrint,
		"saveas":   canExport,
		"comment":  canUpdate,
	}
	if claims.WatermarkEnabled || rc.WatermarkEnabled {
		data["watermark"] = map[string]any{
			"type":  1,
			"value": claims.UserName,
		}
	}
	writeWPSOK(w, data)
}

func (a *Adapter) handleFileUpload(w http.ResponseWriter, r *http.Request, fileID string) {
	rawBody, err := readBoundedBody(r.Body, maxWPSUploadBytes)
	if err != nil {
		writeWPSError(w, http.StatusRequestEntityTooLarge, 40013, err.Error())
		return
	}
	bodySum := sha256.Sum256(rawBody)
	bodySHA256 := hex.EncodeToString(bodySum[:])

	claims, rc, status, msg := a.authenticateCallback(r, fileID, bodySHA256)
	if status != http.StatusOK {
		writeWPSError(w, status, wpsCodeForStatus(status), msg)
		return
	}
	if !claims.CanWrite || !rc.AllowEdit {
		writeWPSError(w, http.StatusForbidden, 40003, "writeback denied: read-only token or allow_edit=false")
		return
	}

	rec, ok := a.getFileRecord(fileID)
	if !ok {
		writeWPSError(w, http.StatusNotFound, 40004, "file not found")
		return
	}

	filePayload, err := extractUploadedFileBytes(r.Header.Get("Content-Type"), rawBody)
	if err != nil {
		writeWPSError(w, http.StatusBadRequest, 40005, err.Error())
		return
	}
	fileSum := sha256.Sum256(filePayload)
	newSHA256 := hex.EncodeToString(fileSum[:])

	vfsReq, err := http.NewRequestWithContext(r.Context(), http.MethodPut, rec.VFSStreamURL, bytes.NewReader(filePayload))
	if err != nil {
		writeWPSError(w, http.StatusBadGateway, 50002, "failed to build VFS writeback request")
		return
	}
	vfsReq.ContentLength = int64(len(filePayload))
	vfsReq.Header.Set("Content-Type", "application/octet-stream")
	if rec.SHA256 != "" {
		vfsReq.Header.Set(headerExpectedSHA256, rec.SHA256)
	}
	if rec.PluginToken != "" {
		vfsReq.Header.Set(headerFDBasePluginToken, rec.PluginToken)
	}

	vfsResp, err := a.vfsClient.Do(vfsReq)
	if err != nil {
		writeWPSError(w, http.StatusBadGateway, 50002, scrubSecrets(err.Error(), rc.AppSecret, rec.PluginToken))
		return
	}
	defer vfsResp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(vfsResp.Body, maxWPSResponseBytes))

	if vfsResp.StatusCode == http.StatusConflict || vfsResp.StatusCode == http.StatusPreconditionFailed {
		writeWPSError(w, http.StatusConflict, 40009, "optimistic lock conflict: file was modified concurrently")
		return
	}
	if vfsResp.StatusCode < 200 || vfsResp.StatusCode >= 300 {
		writeWPSError(w, http.StatusBadGateway, 50002, fmt.Sprintf("VFS writeback returned HTTP %d", vfsResp.StatusCode))
		return
	}

	if respSHA := strings.TrimSpace(vfsResp.Header.Get("X-File-SHA256")); respSHA != "" {
		newSHA256 = respSHA
	}

	now := a.cfg.Now().Unix()
	a.mu.Lock()
	elem, exists := a.files[fileID]
	if !exists {
		a.mu.Unlock()
		writeWPSError(w, http.StatusNotFound, 40004, "file not found")
		return
	}
	a.filesLRU.MoveToFront(elem)
	stored := elem.Value.(*wpsFileLRUEntry).rec
	stored.Version++
	stored.Size = int64(len(filePayload))
	stored.SHA256 = newSHA256
	stored.ModifyTime = now
	stored.ModifierID = claims.UserID
	updated := *stored
	a.mu.Unlock()

	writeWPSOK(w, map[string]any{
		"id":          updated.ID,
		"name":        updated.Name,
		"version":     updated.Version,
		"size":        updated.Size,
		"modify_time": updated.ModifyTime,
	})
}

func extractUploadedFileBytes(contentType string, rawBody []byte) ([]byte, error) {
	if contentType != "" {
		mediaType, params, err := mime.ParseMediaType(contentType)
		if err == nil && strings.HasPrefix(strings.ToLower(mediaType), "multipart/") {
			boundary := params["boundary"]
			if boundary == "" {
				return nil, errors.New("missing multipart boundary")
			}
			mr := multipart.NewReader(bytes.NewReader(rawBody), boundary)
			for {
				part, pErr := mr.NextPart()
				if errors.Is(pErr, io.EOF) {
					break
				}
				if pErr != nil {
					return nil, fmt.Errorf("read multipart upload: %w", pErr)
				}
				if part.FormName() == "file" || part.FileName() != "" {
					data, rErr := readBoundedBody(part, maxWPSUploadBytes)
					_ = part.Close()
					return data, rErr
				}
				_ = part.Close()
			}
			return nil, errors.New("multipart upload missing file part")
		}
	}
	return rawBody, nil
}

func (a *Adapter) handleUsers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeWPSError(w, http.StatusMethodNotAllowed, 40005, "method not allowed")
		return
	}
	claims, _, status, msg := a.authenticateCallback(r, "", "")
	if status != http.StatusOK {
		writeWPSError(w, status, wpsCodeForStatus(status), msg)
		return
	}

	var requestedIDs []string
	for _, raw := range r.URL.Query()["user_ids"] {
		for _, part := range strings.Split(raw, ",") {
			if id := strings.TrimSpace(part); id != "" {
				requestedIDs = append(requestedIDs, id)
			}
		}
	}
	if len(requestedIDs) == 0 && claims.UserID != "" {
		requestedIDs = []string{claims.UserID}
	}

	a.mu.Lock()
	users := make([]wpsUserRecord, 0, len(requestedIDs))
	for _, id := range requestedIDs {
		if elem, ok := a.users[id]; ok {
			a.usersLRU.MoveToFront(elem)
			users = append(users, elem.Value.(*wpsUserLRUEntry).rec)
		}
	}
	a.mu.Unlock()

	writeWPSOK(w, users)
}

func wpsCodeForStatus(status int) int {
	switch status {
	case http.StatusUnauthorized:
		return 40002
	case http.StatusForbidden:
		return 40003
	case http.StatusNotFound:
		return 40004
	case http.StatusConflict:
		return 40009
	default:
		return 40005
	}
}

func writeWPSOK(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, map[string]any{
		"code": 0,
		"data": data,
	})
}

func writeWPSError(w http.ResponseWriter, status, code int, msg string) {
	writeJSON(w, status, map[string]any{
		"code":    code,
		"message": msg,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
