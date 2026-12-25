package main

import (
	"bytes"
	"compress/gzip"
	"embed"
	"io/fs"
	"path"
	"strings"
)

//go:embed web/*
var embeddedWebFS embed.FS

//go:embed fdbase-extension.json
var embeddedManifest []byte

// MaxWebAssetsGzipBytes enforces the hard <= 35 KiB gzip budget for embedded ext-external-portal/web assets.
const MaxWebAssetsGzipBytes = 35 * 1024

// WebAssetInfo describes one embedded static asset file.
type WebAssetInfo struct {
	Path        string
	ContentType string
	RawBytes    int
	GzipBytes   int
}

func inferWebMIME(name string) string {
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

// ReadEmbeddedWebAsset safely loads a static web asset under `web/` for `/apps/ext-external-portal/*`.
func ReadEmbeddedWebAsset(relPath string) ([]byte, string, bool) {
	trimmed := strings.TrimSpace(relPath)
	if idx := strings.IndexByte(trimmed, '?'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if strings.ContainsAny(trimmed, "\\\x00\r\n") || strings.Contains(trimmed, "..") {
		return nil, "", false
	}
	trimmed = strings.TrimPrefix(trimmed, "/apps/ext-external-portal")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		trimmed = "index.html"
	}
	clean := path.Clean(trimmed)
	if clean == "." || strings.HasPrefix(clean, "..") || strings.Contains(clean, "/") {
		return nil, "", false
	}
	data, err := fs.ReadFile(embeddedWebFS, "web/"+clean)
	if err != nil {
		return nil, "", false
	}
	return data, inferWebMIME(clean), true
}

// MeasureEmbeddedWebAssets computes raw and gzip sizes across all embedded web files.
func MeasureEmbeddedWebAssets() ([]WebAssetInfo, int, error) {
	entries, err := fs.ReadDir(embeddedWebFS, "web")
	if err != nil {
		return nil, 0, err
	}
	infos := make([]WebAssetInfo, 0, len(entries))
	totalGzip := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedWebFS, "web/"+e.Name())
		if err != nil {
			return nil, 0, err
		}
		var gz bytes.Buffer
		w, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
		_, _ = w.Write(raw)
		_ = w.Close()
		totalGzip += gz.Len()
		infos = append(infos, WebAssetInfo{
			Path:        "web/" + e.Name(),
			ContentType: inferWebMIME(e.Name()),
			RawBytes:    len(raw),
			GzipBytes:   gz.Len(),
		})
	}
	return infos, totalGzip, nil
}
