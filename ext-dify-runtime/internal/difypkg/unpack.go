// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package difypkg

import (
	"archive/zip"
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// DefaultMaxFiles caps the number of entries in a single .difypkg ZIP archive.
	DefaultMaxFiles = 2000
	// DefaultMaxFileBytes caps any single uncompressed entry (16 MiB).
	DefaultMaxFileBytes int64 = 16 << 20
	// DefaultMaxTotalBytes caps total uncompressed archive size (128 MiB).
	DefaultMaxTotalBytes int64 = 128 << 20
	// DefaultMaxCompressionRatio flags ZIP bombs when uncompressed bytes exceed
	// compressed bytes by this factor (applied to files > 1 MiB).
	DefaultMaxCompressionRatio = 100

	zipRatioCheckThreshold int64 = 1 << 20
)

var (
	ErrPathTraversal  = errors.New("difypkg: path traversal detected")
	ErrSymlinkDenied  = errors.New("difypkg: symlink entry forbidden")
	ErrDuplicateEntry = errors.New("difypkg: duplicate archive entry")
	ErrZipBomb        = errors.New("difypkg: archive exceeds decompression safety limits")
	ErrSignature      = errors.New("difypkg: invalid or missing RSA signature")
)

// UnpackOptions configures security limits for .difypkg ZIP extraction.
type UnpackOptions struct {
	MaxFiles            int
	MaxFileBytes        int64
	MaxTotalBytes       int64
	MaxCompressionRatio int
	RequireSignature    bool
	PublicKeys          []*rsa.PublicKey
}

func (o UnpackOptions) normalized() UnpackOptions {
	if o.MaxFiles <= 0 {
		o.MaxFiles = DefaultMaxFiles
	}
	if o.MaxFileBytes <= 0 {
		o.MaxFileBytes = DefaultMaxFileBytes
	}
	if o.MaxTotalBytes <= 0 {
		o.MaxTotalBytes = DefaultMaxTotalBytes
	}
	if o.MaxCompressionRatio <= 0 {
		o.MaxCompressionRatio = DefaultMaxCompressionRatio
	}
	return o
}

// ParseRSAPublicKeyPEM parses a PEM-encoded PKIX or PKCS#1 RSA public key.
func ParseRSAPublicKeyPEM(pemBytes []byte) (*rsa.PublicKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("%w: failed to decode PEM block", ErrSignature)
	}
	if pub, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return nil, fmt.Errorf("%w: public key is not RSA", ErrSignature)
		}
		return rsaPub, nil
	}
	rsaPub, err := x509.ParsePKCS1PublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: parse RSA public key: %v", ErrSignature, err)
	}
	return rsaPub, nil
}

// UnpackFile safely extracts a .difypkg archive from disk into destDir using
// streaming zip.OpenReader (avoiding unbounded full-file reads into memory).
func UnpackFile(zipPath, destDir string, opts UnpackOptions) error {
	opts = opts.normalized()
	st, err := os.Stat(zipPath)
	if err != nil {
		return fmt.Errorf("difypkg: stat archive %q: %w", zipPath, err)
	}
	if st.Size() > opts.MaxTotalBytes {
		return fmt.Errorf("%w: archive file size %d exceeds limit %d", ErrZipBomb, st.Size(), opts.MaxTotalBytes)
	}
	rc, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("difypkg: open zip archive %q: %w", zipPath, err)
	}
	defer rc.Close()
	return unpackZipReader(&rc.Reader, destDir, opts)
}

// UnpackBytes safely extracts a .difypkg archive from memory into destDir.
func UnpackBytes(raw []byte, destDir string, opts UnpackOptions) error {
	opts = opts.normalized()
	if int64(len(raw)) > opts.MaxTotalBytes {
		return fmt.Errorf("%w: archive size %d exceeds limit %d", ErrZipBomb, len(raw), opts.MaxTotalBytes)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return fmt.Errorf("difypkg: open zip archive: %w", err)
	}
	return unpackZipReader(zr, destDir, opts)
}

func unpackZipReader(zr *zip.Reader, destDir string, opts UnpackOptions) error {
	opts = opts.normalized()
	if strings.TrimSpace(destDir) == "" {
		return errors.New("difypkg: destination directory is required")
	}
	if len(zr.File) == 0 {
		return errors.New("difypkg: archive is empty")
	}
	if len(zr.File) > opts.MaxFiles {
		return fmt.Errorf("%w: file count %d exceeds limit %d", ErrZipBomb, len(zr.File), opts.MaxFiles)
	}

	if opts.RequireSignature {
		if err := VerifyArchiveSignatureWithOptions(zr, opts); err != nil {
			return err
		}
	}

	cleanDest, err := filepath.Abs(destDir)
	if err != nil {
		return fmt.Errorf("difypkg: resolve destination path: %w", err)
	}
	if err := os.MkdirAll(cleanDest, 0o750); err != nil {
		return fmt.Errorf("difypkg: create destination dir: %w", err)
	}
	root, err := os.OpenRoot(cleanDest)
	if err != nil {
		return fmt.Errorf("difypkg: open root dir: %w", err)
	}
	defer root.Close()

	seen := make(map[string]struct{}, len(zr.File))
	var totalBytes int64

	for _, f := range zr.File {
		rel, err := sanitizeArchivePath(f.Name)
		if err != nil {
			return err
		}
		if rel == "" {
			continue
		}
		if _, dup := seen[rel]; dup {
			return fmt.Errorf("%w: %q", ErrDuplicateEntry, rel)
		}
		seen[rel] = struct{}{}

		if isSymlinkEntry(f) {
			return fmt.Errorf("%w: %q", ErrSymlinkDenied, f.Name)
		}
		if isSpecialFileEntry(f) {
			return fmt.Errorf("difypkg: unsupported special file mode in %q", f.Name)
		}

		// Reject any pre-existing symlink along any ancestor or target component within root.
		if err := ensureNoSymlinkComponents(root, rel); err != nil {
			return err
		}

		if f.FileInfo().IsDir() {
			if err := mkdirAllNoSymlink(root, rel, 0o750); err != nil {
				return fmt.Errorf("difypkg: create dir %q: %w", rel, err)
			}
			continue
		}

		if f.UncompressedSize64 > uint64(opts.MaxFileBytes) {
			return fmt.Errorf("%w: entry %q declared size %d exceeds %d", ErrZipBomb, rel, f.UncompressedSize64, opts.MaxFileBytes)
		}

		if dir := path.Dir(rel); dir != "." && dir != "" {
			if err := mkdirAllNoSymlink(root, dir, 0o750); err != nil {
				return fmt.Errorf("difypkg: create parent dir for %q: %w", rel, err)
			}
		}

		written, err := extractEntryBounded(root, f, rel, opts, &totalBytes)
		if err != nil {
			return err
		}
		if written > zipRatioCheckThreshold {
			if f.Method != zip.Store && f.CompressedSize64 == 0 {
				_ = root.Remove(rel)
				return fmt.Errorf("%w: entry %q non-store entry reports zero compressed size", ErrZipBomb, rel)
			}
			if f.CompressedSize64 > 0 {
				ratio := float64(written) / float64(f.CompressedSize64)
				if ratio > float64(opts.MaxCompressionRatio) {
					_ = root.Remove(rel)
					return fmt.Errorf("%w: entry %q compression ratio %.1f exceeds %d", ErrZipBomb, rel, ratio, opts.MaxCompressionRatio)
				}
			}
		}
	}

	return nil
}

func ensureNoSymlinkComponents(root *os.Root, rel string) error {
	parts := strings.Split(rel, "/")
	cur := ""
	for _, seg := range parts {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		st, err := root.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("%w: stat %q: %v", ErrSymlinkDenied, cur, err)
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: path component %q is a symlink", ErrSymlinkDenied, cur)
		}
	}
	return nil
}

func mkdirAllNoSymlink(root *os.Root, rel string, perm os.FileMode) error {
	parts := strings.Split(rel, "/")
	cur := ""
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		st, err := root.Lstat(cur)
		if err == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: parent component %q is a symlink", ErrSymlinkDenied, cur)
			}
			if !st.IsDir() {
				return fmt.Errorf("path component %q exists and is not a directory", cur)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := root.Mkdir(cur, perm); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

func extractEntryBounded(root *os.Root, f *zip.File, rel string, opts UnpackOptions, totalBytes *int64) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, fmt.Errorf("difypkg: open entry %q: %w", f.Name, err)
	}
	defer rc.Close()

	// Ensure no pre-existing symlink exists at any path component.
	if err := ensureNoSymlinkComponents(root, rel); err != nil {
		return 0, err
	}

	out, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return 0, fmt.Errorf("difypkg: create file %q: %w", f.Name, err)
	}

	remaining := opts.MaxTotalBytes - *totalBytes
	if remaining < 0 {
		_ = out.Close()
		_ = root.Remove(rel)
		return 0, fmt.Errorf("%w: total uncompressed bytes exceeded %d", ErrZipBomb, opts.MaxTotalBytes)
	}
	entryLimit := opts.MaxFileBytes
	if remaining < entryLimit {
		entryLimit = remaining
	}

	n, copyErr := io.Copy(out, io.LimitReader(rc, entryLimit+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = root.Remove(rel)
		return 0, fmt.Errorf("difypkg: extract %q: %w", f.Name, copyErr)
	}
	if closeErr != nil {
		_ = root.Remove(rel)
		return 0, fmt.Errorf("difypkg: close %q: %w", f.Name, closeErr)
	}
	if n > entryLimit {
		_ = root.Remove(rel)
		return 0, fmt.Errorf("%w: entry %q actual size exceeds safety cap (%d bytes)", ErrZipBomb, f.Name, entryLimit)
	}

	*totalBytes += n
	if *totalBytes > opts.MaxTotalBytes {
		_ = root.Remove(rel)
		return 0, fmt.Errorf("%w: total uncompressed size %d exceeds limit %d", ErrZipBomb, *totalBytes, opts.MaxTotalBytes)
	}
	return n, nil
}

func sanitizeArchivePath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("%w: empty or NUL path", ErrPathTraversal)
	}
	if strings.Contains(raw, "\\") {
		return "", fmt.Errorf("%w: backslash in %q", ErrPathTraversal, raw)
	}
	if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && raw[1] == ':') {
		return "", fmt.Errorf("%w: absolute path %q", ErrPathTraversal, raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: parent segment in %q", ErrPathTraversal, raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: %q", ErrPathTraversal, raw)
	}
	return cleaned, nil
}

func isSymlinkEntry(f *zip.File) bool {
	if f.Mode()&os.ModeSymlink != 0 {
		return true
	}
	// Unix S_IFLNK (0120000) in upper 16 bits of ExternalAttrs.
	unixMode := (f.ExternalAttrs >> 16) & 0o170000
	return unixMode == 0o120000
}

func isSpecialFileEntry(f *zip.File) bool {
	m := f.Mode()
	return m&(os.ModeDevice|os.ModeCharDevice|os.ModeNamedPipe|os.ModeSocket) != 0
}

type zipCommentSignature struct {
	Signature string `json:"signature"`
	Time      int64  `json:"time"`
}

// VerifyArchiveSignature validates a .difypkg ZIP comment RSA-SHA256 signature
// against one of the trusted public keys using default safety limits.
func VerifyArchiveSignature(zr *zip.Reader, pubKeys []*rsa.PublicKey) error {
	return VerifyArchiveSignatureWithOptions(zr, UnpackOptions{PublicKeys: pubKeys})
}

// VerifyArchiveSignatureWithOptions validates a .difypkg ZIP comment RSA-SHA256 signature
// while strictly enforcing path sanitization, symlink rejection, per-file & cumulative
// Zip Bomb decompression limits, and entry path binding in the digest.
func VerifyArchiveSignatureWithOptions(zr *zip.Reader, opts UnpackOptions) error {
	opts = opts.normalized()
	if len(opts.PublicKeys) == 0 {
		return fmt.Errorf("%w: no trusted public keys configured", ErrSignature)
	}
	comment := strings.TrimSpace(zr.Comment)
	if comment == "" {
		return fmt.Errorf("%w: archive comment is empty", ErrSignature)
	}
	var sig zipCommentSignature
	if err := json.Unmarshal([]byte(comment), &sig); err != nil {
		return fmt.Errorf("%w: invalid signature comment JSON: %v", ErrSignature, err)
	}
	if sig.Signature == "" || sig.Time <= 0 {
		return fmt.Errorf("%w: missing signature or timestamp", ErrSignature)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(sig.Signature)
	if err != nil {
		return fmt.Errorf("%w: decode base64 signature: %v", ErrSignature, err)
	}

	digest, err := computeArchiveDigest(zr, sig.Time, opts)
	if err != nil {
		return err
	}

	for _, pub := range opts.PublicKeys {
		if pub == nil {
			continue
		}
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sigBytes); err == nil {
			return nil
		}
		if err := rsa.VerifyPSS(pub, crypto.SHA256, digest[:], sigBytes, nil); err == nil {
			return nil
		}
	}
	return fmt.Errorf("%w: signature verification failed against %d key(s)", ErrSignature, len(opts.PublicKeys))
}

func computeArchiveDigest(zr *zip.Reader, createdAt int64, opts UnpackOptions) ([32]byte, error) {
	opts = opts.normalized()
	if len(zr.File) > opts.MaxFiles {
		return [32]byte{}, fmt.Errorf("%w: file count %d exceeds limit %d", ErrZipBomb, len(zr.File), opts.MaxFiles)
	}
	h := sha256.New()
	seen := make(map[string]struct{}, len(zr.File))
	var totalBytes int64

	for _, f := range zr.File {
		rel, err := sanitizeArchivePath(f.Name)
		if err != nil {
			return [32]byte{}, err
		}
		if rel == "" {
			continue
		}
		if _, dup := seen[rel]; dup {
			return [32]byte{}, fmt.Errorf("%w: %q", ErrDuplicateEntry, rel)
		}
		seen[rel] = struct{}{}
		if isSymlinkEntry(f) {
			return [32]byte{}, fmt.Errorf("%w: %q", ErrSymlinkDenied, f.Name)
		}
		if isSpecialFileEntry(f) {
			return [32]byte{}, fmt.Errorf("difypkg: unsupported special file mode in %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.UncompressedSize64 > uint64(opts.MaxFileBytes) {
			return [32]byte{}, fmt.Errorf("%w: entry %q declared size %d exceeds %d", ErrZipBomb, rel, f.UncompressedSize64, opts.MaxFileBytes)
		}
		remaining := opts.MaxTotalBytes - totalBytes
		if remaining < 0 {
			return [32]byte{}, fmt.Errorf("%w: total uncompressed bytes exceeded %d", ErrZipBomb, opts.MaxTotalBytes)
		}
		entryLimit := opts.MaxFileBytes
		if remaining < entryLimit {
			entryLimit = remaining
		}

		rc, err := f.Open()
		if err != nil {
			return [32]byte{}, fmt.Errorf("difypkg: hash entry %q: %w", rel, err)
		}
		fh := sha256.New()
		n, copyErr := io.Copy(fh, io.LimitReader(rc, entryLimit+1))
		_ = rc.Close()
		if copyErr != nil {
			return [32]byte{}, fmt.Errorf("difypkg: read entry %q for hash: %w", rel, copyErr)
		}
		if n > entryLimit {
			return [32]byte{}, fmt.Errorf("%w: entry %q actual size exceeds safety cap (%d bytes)", ErrZipBomb, rel, entryLimit)
		}
		totalBytes += n
		if totalBytes > opts.MaxTotalBytes {
			return [32]byte{}, fmt.Errorf("%w: total uncompressed size %d exceeds limit %d", ErrZipBomb, totalBytes, opts.MaxTotalBytes)
		}
		if n > zipRatioCheckThreshold {
			if f.Method != zip.Store && f.CompressedSize64 == 0 {
				return [32]byte{}, fmt.Errorf("%w: entry %q non-store entry reports zero compressed size", ErrZipBomb, rel)
			}
			if f.CompressedSize64 > 0 && float64(n)/float64(f.CompressedSize64) > float64(opts.MaxCompressionRatio) {
				return [32]byte{}, fmt.Errorf("%w: entry %q compression ratio exceeds %d", ErrZipBomb, rel, opts.MaxCompressionRatio)
			}
		}

		// Bind canonical relative path + NUL delimiter + content digest so renaming/swapping files breaks the signature.
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(fh.Sum(nil))
	}
	h.Write([]byte(strconv.FormatInt(createdAt, 10)))
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}
