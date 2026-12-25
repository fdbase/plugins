package ui

import (
	"bytes"
	"compress/gzip"
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed assets/*
var embeddedAssetsFS embed.FS

// MountPrefix is the canonical L2 static mount prefix for ext-mail-archive.
const MountPrefix = "/apps/ext-mail-archive"

// MaxAssetsGzipBytes enforces the hard <= 35 KB gzip budget for ext-mail-archive embedded UI.
const MaxAssetsGzipBytes = 35 * 1024

// AssetInfo describes one embedded static asset and its raw/gzip footprint.
type AssetInfo struct {
	Path        string
	ContentType string
	RawBytes    int
	GzipBytes   int
}

func inferMIME(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json"
	default:
		return "application/octet-stream"
	}
}

// ReadAsset safely loads a static file under `assets/` for `/apps/ext-mail-archive/*`.
// Strictly rejects path traversal, null bytes, backslashes, and subdirectories.
func ReadAsset(relPath string) ([]byte, string, bool) {
	trimmed := strings.TrimSpace(relPath)
	if strings.ContainsAny(trimmed, "\\\x00\r\n") || strings.Contains(trimmed, "..") {
		return nil, "", false
	}
	trimmed = strings.TrimPrefix(trimmed, MountPrefix)
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		trimmed = "index.html"
	}
	clean := path.Clean(trimmed)
	if clean == "." || strings.HasPrefix(clean, "..") || strings.Contains(clean, "/") {
		return nil, "", false
	}
	data, err := fs.ReadFile(embeddedAssetsFS, "assets/"+clean)
	if err != nil {
		return nil, "", false
	}
	return data, inferMIME(clean), true
}

// ServeAssetHTTP serves embedded static assets with strict nosniff and MIME headers.
func ServeAssetHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data, contentType, ok := ReadAsset(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

// MeasureAssets computes raw and BestCompression gzip sizes across all embedded UI files.
func MeasureAssets() ([]AssetInfo, int, error) {
	entries, err := fs.ReadDir(embeddedAssetsFS, "assets")
	if err != nil {
		return nil, 0, err
	}
	infos := make([]AssetInfo, 0, len(entries))
	totalGzip := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedAssetsFS, "assets/"+e.Name())
		if err != nil {
			return nil, 0, err
		}
		var gz bytes.Buffer
		w, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
		_, _ = w.Write(raw)
		_ = w.Close()
		totalGzip += gz.Len()
		infos = append(infos, AssetInfo{
			Path:        "assets/" + e.Name(),
			ContentType: inferMIME(e.Name()),
			RawBytes:    len(raw),
			GzipBytes:   gz.Len(),
		})
	}
	return infos, totalGzip, nil
}
