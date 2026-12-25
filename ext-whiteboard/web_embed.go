package main

import (
	"bytes"
	"compress/gzip"
	"embed"
	"io/fs"
	"path"
	"strings"
)

//go:embed ui/*
var embeddedUIFS embed.FS

//go:embed fdbase-extension.json
var embeddedManifestJSON []byte

// MaxUIAssetsGzipBytes enforces the hard < 35 KiB gzip budget for embedded ext-whiteboard/ui assets.
const MaxUIAssetsGzipBytes = 35 * 1024

// UIAssetInfo describes one embedded static UI asset file.
type UIAssetInfo struct {
	Path        string
	ContentType string
	RawBytes    int
	GzipBytes   int
}

func inferUIMIME(name string) string {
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

// ReadEmbeddedUIAsset safely loads a static UI asset under `ui/` for `/apps/ext-whiteboard/*`.
func ReadEmbeddedUIAsset(relPath string) ([]byte, string, bool) {
	trimmed := strings.TrimSpace(relPath)
	if strings.ContainsAny(trimmed, "\\\x00\r\n") || strings.Contains(trimmed, "..") {
		return nil, "", false
	}
	trimmed = strings.TrimPrefix(trimmed, "/apps/ext-whiteboard")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		trimmed = "index.html"
	}
	clean := path.Clean(trimmed)
	if clean == "." || strings.HasPrefix(clean, "..") || strings.Contains(clean, "/") {
		return nil, "", false
	}
	data, err := fs.ReadFile(embeddedUIFS, "ui/"+clean)
	if err != nil {
		return nil, "", false
	}
	return data, inferUIMIME(clean), true
}

// MeasureEmbeddedUIAssets computes raw and gzip sizes across all embedded UI files.
func MeasureEmbeddedUIAssets() ([]UIAssetInfo, int, error) {
	entries, err := fs.ReadDir(embeddedUIFS, "ui")
	if err != nil {
		return nil, 0, err
	}
	infos := make([]UIAssetInfo, 0, len(entries))
	totalGzip := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedUIFS, "ui/"+e.Name())
		if err != nil {
			return nil, 0, err
		}
		var gz bytes.Buffer
		w, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
		_, _ = w.Write(raw)
		_ = w.Close()
		totalGzip += gz.Len()
		infos = append(infos, UIAssetInfo{
			Path:        "ui/" + e.Name(),
			ContentType: inferUIMIME(e.Name()),
			RawBytes:    len(raw),
			GzipBytes:   gz.Len(),
		})
	}
	return infos, totalGzip, nil
}
