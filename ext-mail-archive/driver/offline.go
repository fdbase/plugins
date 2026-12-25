package driver

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fdbase/plugins/ext-mail-archive/storage"
)

const (
	// DefaultMaxOfflineMsgBytes caps each offline .eml / archive entry at 128 MiB.
	DefaultMaxOfflineMsgBytes int64 = 128 << 20
	// DefaultMaxTotalArchiveBytes caps cumulative decompressed bytes across a single .zip/.tar.gz archive (4 GiB).
	DefaultMaxTotalArchiveBytes int64 = 4 << 30
)

var (
	// ErrPSTOutOfProcessRequired enforces Decision 4A (zero GPL libpst linking in Go binary).
	ErrPSTOutOfProcessRequired = errors.New("offline_import: .pst/.ost files must be converted out-of-process to standard .eml or .mbox before import (zero-GPL boundary)")
	// ErrUnsafeImportPath is returned when an import_path escapes AllowedImportRoot or contains a symlink.
	ErrUnsafeImportPath = errors.New("offline_import: path escapes allowed import root or contains forbidden symlink")
	// ErrArchiveQuotaExceeded is returned when an archive exceeds per-entry or cumulative decompressed ceilings.
	ErrArchiveQuotaExceeded = errors.New("offline_import: archive exceeds decompressed size ceiling")
)

// OfflineOptions configures sandbox boundaries and archive bomb ceilings for OfflineImportDriver.
type OfflineOptions struct {
	// AllowedImportRoot confines all offline imports strictly inside this directory (required, fail-closed).
	AllowedImportRoot string
	// MaxMessageBytes caps any single .eml or archive entry (defaults to 128 MiB).
	MaxMessageBytes int64
	// MaxTotalArchiveBytes caps cumulative decompressed bytes per .zip/.tar.gz (defaults to 4 GiB).
	MaxTotalArchiveBytes int64
}

// OfflineImportDriver implements MailSourceDriver for cold-start bulk imports of
// standard .eml files, directories, .zip/.tar.gz archives, and .mbox (MBOXO/MBOXRD) streams.
type OfflineImportDriver struct {
	allowedRoot          string
	maxMsgBytes          int64
	maxTotalArchiveBytes int64
}

// NewOfflineImportDriver creates a sandboxed OfflineImportDriver.
func NewOfflineImportDriver(opts OfflineOptions) *OfflineImportDriver {
	maxMsg := opts.MaxMessageBytes
	if maxMsg <= 0 {
		maxMsg = DefaultMaxOfflineMsgBytes
	}
	maxTotal := opts.MaxTotalArchiveBytes
	if maxTotal <= 0 {
		maxTotal = DefaultMaxTotalArchiveBytes
	}
	return &OfflineImportDriver{
		allowedRoot:          strings.TrimSpace(opts.AllowedImportRoot),
		maxMsgBytes:          maxMsg,
		maxTotalArchiveBytes: maxTotal,
	}
}

func (d *OfflineImportDriver) Name() string { return "offline_import" }

// resolveSafePath enforces fail-closed root confinement and rejects symlinks anywhere along the path.
func (d *OfflineImportDriver) resolveSafePath(rawPath string) (string, error) {
	if d.allowedRoot == "" {
		return "", fmt.Errorf("%w: allowed import root not configured", ErrUnsafeImportPath)
	}
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", errors.New("offline_import: import_path is required")
	}
	if strings.ContainsRune(p, '\x00') {
		return "", fmt.Errorf("%w: NUL byte in path", ErrUnsafeImportPath)
	}
	absRoot, err := filepath.Abs(d.allowedRoot)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnsafeImportPath, err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("%w: invalid root: %v", ErrUnsafeImportPath, err)
	}

	var rel string
	if filepath.IsAbs(p) {
		cleanP := filepath.Clean(p)
		if r, rErr := filepath.Rel(realRoot, cleanP); rErr == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) && !filepath.IsAbs(r) {
			rel = r
		} else if r2, rErr2 := filepath.Rel(absRoot, cleanP); rErr2 == nil && r2 != ".." && !strings.HasPrefix(r2, ".."+string(filepath.Separator)) && !filepath.IsAbs(r2) {
			rel = r2
		} else {
			return "", fmt.Errorf("%w: %q is outside %q", ErrUnsafeImportPath, rawPath, realRoot)
		}
	} else {
		candidate := filepath.Clean(filepath.Join(realRoot, p))
		r, rErr := filepath.Rel(realRoot, candidate)
		if rErr != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
			return "", fmt.Errorf("%w: %q is outside %q", ErrUnsafeImportPath, rawPath, realRoot)
		}
		rel = r
	}
	candidate := filepath.Join(realRoot, rel)

	// Reject symlinks on every path component inside realRoot.
	cur := realRoot
	if rel != "." {
		for _, seg := range strings.Split(rel, string(filepath.Separator)) {
			if seg == "" || seg == "." {
				continue
			}
			cur = filepath.Join(cur, seg)
			linfo, lErr := os.Lstat(cur)
			if lErr != nil {
				return "", lErr
			}
			if linfo.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("%w: symlink %q rejected", ErrUnsafeImportPath, seg)
			}
		}
	}

	// Final canonical check after symlink evaluation.
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	relReal, err := filepath.Rel(realRoot, realTarget)
	if err != nil || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: resolved path escapes root", ErrUnsafeImportPath)
	}
	return realTarget, nil
}

func (d *OfflineImportDriver) Probe(_ context.Context, acc storage.MailAccount, _ *TransientCreds) (*ProbeResult, error) {
	p, _ := acc.Config["import_path"].(string)
	if strings.TrimSpace(p) == "" {
		return &ProbeResult{OK: false, Message: "import_path is required"}, errors.New("offline_import: import_path is required")
	}
	low := strings.ToLower(p)
	if strings.HasSuffix(low, ".pst") || strings.HasSuffix(low, ".ost") {
		return &ProbeResult{OK: false, Message: ErrPSTOutOfProcessRequired.Error()}, ErrPSTOutOfProcessRequired
	}
	safePath, err := d.resolveSafePath(p)
	if err != nil {
		return &ProbeResult{OK: false, Message: err.Error()}, err
	}
	if _, err := os.Stat(safePath); err != nil {
		return &ProbeResult{OK: false, Message: err.Error()}, err
	}
	return &ProbeResult{OK: true, Message: "offline source readable"}, nil
}

func (d *OfflineImportDriver) DiscoverFolders(_ context.Context, acc storage.MailAccount, _ *TransientCreds) ([]RemoteFolder, error) {
	p, _ := acc.Config["import_path"].(string)
	return []RemoteFolder{{
		RemoteName:  filepath.Base(p),
		DisplayName: filepath.Base(p),
		SpecialUse:  "archive",
		SyncPolicy:  "sync",
	}}, nil
}

func (d *OfflineImportDriver) SyncWindow(
	ctx context.Context,
	req SyncWindowRequest,
	_ *TransientCreds,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
) (*SyncWindowResult, error) {
	p, _ := req.Account.Config["import_path"].(string)
	if strings.TrimSpace(p) == "" {
		return nil, errors.New("offline_import: import_path is required")
	}
	low := strings.ToLower(p)
	if strings.HasSuffix(low, ".pst") || strings.HasSuffix(low, ".ost") {
		return nil, ErrPSTOutOfProcessRequired
	}
	safePath, err := d.resolveSafePath(p)
	if err != nil {
		return nil, err
	}

	res := &SyncWindowResult{}
	info, err := os.Stat(safePath)
	if err != nil {
		return nil, err
	}
	switch {
	case info.IsDir():
		err = d.importDirectory(ctx, safePath, onMessage, res)
	case strings.HasSuffix(low, ".mbox") || strings.HasSuffix(low, ".mbx"):
		f, oErr := os.Open(safePath)
		if oErr != nil {
			return nil, oErr
		}
		defer f.Close()
		err = StreamMBOX(ctx, filepath.Base(safePath), f, onMessage, res)
	case strings.HasSuffix(low, ".eml"):
		err = d.importSingleEML(ctx, safePath, onMessage, res)
	case strings.HasSuffix(low, ".zip"):
		err = d.importZipEMLs(ctx, safePath, onMessage, res)
	case strings.HasSuffix(low, ".tar.gz") || strings.HasSuffix(low, ".tgz"):
		err = d.importTarGzEMLs(ctx, safePath, onMessage, res)
	default:
		return nil, fmt.Errorf("offline_import: unsupported archive extension %q", filepath.Ext(safePath))
	}
	if err != nil {
		return res, err
	}
	res.BackfillDone = true
	return res, nil
}

func (d *OfflineImportDriver) importSingleEML(
	ctx context.Context,
	path string,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	res *SyncWindowResult,
) error {
	linfo, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: symlink %q", ErrUnsafeImportPath, filepath.Base(path))
	}
	if linfo.Size() > d.maxMsgBytes {
		return fmt.Errorf("%w: %s (%d > %d)", ErrArchiveQuotaExceeded, filepath.Base(path), linfo.Size(), d.maxMsgBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	env := RawMessageEnvelope{
		RemoteFolderID: filepath.Base(filepath.Dir(path)),
		RemoteMsgID:    filepath.Base(path),
		InternalDate:   linfo.ModTime().UTC(),
		SizeBytes:      linfo.Size(),
	}
	if err := onMessage(ctx, env, io.LimitReader(f, d.maxMsgBytes)); err != nil {
		return err
	}
	res.FetchedCount++
	return nil
}

func (d *OfflineImportDriver) importDirectory(
	ctx context.Context,
	root string,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	res *SyncWindowResult,
) error {
	return filepath.WalkDir(root, func(p string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Reject any symlink directory or file encountered inside import root!
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %q inside directory", ErrUnsafeImportPath, entry.Name())
		}
		if entry.IsDir() {
			return nil
		}
		low := strings.ToLower(entry.Name())
		switch {
		case strings.HasSuffix(low, ".pst") || strings.HasSuffix(low, ".ost"):
			return ErrPSTOutOfProcessRequired
		case strings.HasSuffix(low, ".eml"):
			return d.importSingleEML(ctx, p, onMessage, res)
		case strings.HasSuffix(low, ".mbox"):
			f, oErr := os.Open(p)
			if oErr != nil {
				return oErr
			}
			defer f.Close()
			return StreamMBOX(ctx, entry.Name(), f, onMessage, res)
		default:
			return nil
		}
	})
}

type quotaReader struct {
	r         io.Reader
	entryRem  int64
	totalRem  *int64
}

func (q *quotaReader) Read(p []byte) (int, error) {
	if q.entryRem <= 0 || *q.totalRem <= 0 {
		// Peek 1 byte to detect overflow beyond limit.
		var one [1]byte
		n, err := q.r.Read(one[:])
		if n > 0 {
			return 0, ErrArchiveQuotaExceeded
		}
		if err == nil {
			return 0, io.EOF
		}
		return 0, err
	}
	maxRead := min(int64(len(p)), q.entryRem, *q.totalRem)
	n, err := q.r.Read(p[:maxRead])
	q.entryRem -= int64(n)
	*q.totalRem -= int64(n)
	return n, err
}

func (d *OfflineImportDriver) importZipEMLs(
	ctx context.Context,
	zipPath string,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	res *SyncWindowResult,
) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	totalRem := d.maxTotalArchiveBytes
	for _, f := range zr.File {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if f.FileInfo().IsDir() || !strings.HasSuffix(strings.ToLower(f.Name), ".eml") {
			continue
		}
		if f.UncompressedSize64 > uint64(d.maxMsgBytes) {
			return fmt.Errorf("%w: zip entry %q exceeds per-message limit", ErrArchiveQuotaExceeded, filepath.Base(f.Name))
		}
		if f.UncompressedSize64 > uint64(totalRem) {
			return fmt.Errorf("%w: zip cumulative decompressed bytes exceeded", ErrArchiveQuotaExceeded)
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		qr := &quotaReader{r: rc, entryRem: d.maxMsgBytes, totalRem: &totalRem}
		env := RawMessageEnvelope{
			RemoteFolderID: filepath.Base(zipPath),
			RemoteMsgID:    filepath.Base(f.Name),
			InternalDate:   f.Modified.UTC(),
			SizeBytes:      int64(f.UncompressedSize64),
		}
		cbErr := onMessage(ctx, env, qr)
		_ = rc.Close()
		if cbErr != nil {
			return cbErr
		}
		res.FetchedCount++
	}
	return nil
}

func (d *OfflineImportDriver) importTarGzEMLs(
	ctx context.Context,
	tgzPath string,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	res *SyncWindowResult,
) error {
	f, err := os.Open(tgzPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	totalRem := d.maxTotalArchiveBytes
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if hdr.Typeflag != tar.TypeReg || !strings.HasSuffix(strings.ToLower(hdr.Name), ".eml") {
			continue
		}
		if hdr.Size < 0 || hdr.Size > d.maxMsgBytes {
			return fmt.Errorf("%w: tar entry %q (%d bytes) exceeds per-message limit", ErrArchiveQuotaExceeded, filepath.Base(hdr.Name), hdr.Size)
		}
		if hdr.Size > totalRem {
			return fmt.Errorf("%w: tar cumulative decompressed bytes exceeded", ErrArchiveQuotaExceeded)
		}
		qr := &quotaReader{r: tr, entryRem: d.maxMsgBytes, totalRem: &totalRem}
		env := RawMessageEnvelope{
			RemoteFolderID: filepath.Base(tgzPath),
			RemoteMsgID:    filepath.Base(hdr.Name),
			InternalDate:   hdr.ModTime.UTC(),
			SizeBytes:      hdr.Size,
		}
		if err := onMessage(ctx, env, qr); err != nil {
			return err
		}
		res.FetchedCount++
	}
}

// StreamMBOX streams an MBOXO / MBOXRD file message-by-message via io.Pipe (bounded RAM)
// while strictly preserving raw CRLF/LF endings and consecutive blank lines (dropping ONLY
// the single blank delimiter line immediately preceding the next "From " separator) so DKIM
// body hashes remain intact, and unescaping MBOXRD `>From ` lines.
func StreamMBOX(
	ctx context.Context,
	sourceName string,
	r io.Reader,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	res *SyncWindowResult,
) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var seq uint64

	var curFromLine string
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 && isMboxSeparator(line) {
			curFromLine = line
			break
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}

	for curFromLine != "" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		seq++
		envSender, envTime := parseMboxFromLine(curFromLine)
		pr, pw := io.Pipe()

		type scanRes struct {
			nextFrom string
			err      error
		}
		scanCh := make(chan scanRes, 1)
		go func() {
			var nextFrom string
			var pendingBlanks [][]byte
			flushBlanks := func(keepAll bool) error {
				n := len(pendingBlanks)
				if !keepAll && n > 0 {
					// Drop ONLY the single delimiter blank line right before the next "From " separator.
					n--
				}
				for i := 0; i < n; i++ {
					if _, wErr := pw.Write(pendingBlanks[i]); wErr != nil {
						return wErr
					}
				}
				pendingBlanks = pendingBlanks[:0]
				return nil
			}
			for {
				line, err := br.ReadString('\n')
				if len(line) > 0 {
					if isMboxSeparator(line) {
						if wErr := flushBlanks(false); wErr != nil {
							_ = pw.CloseWithError(wErr)
							scanCh <- scanRes{err: wErr}
							return
						}
						nextFrom = line
						break
					}
					if line == "\n" || line == "\r\n" {
						pendingBlanks = append(pendingBlanks, []byte(line))
						if errors.Is(err, io.EOF) {
							if wErr := flushBlanks(true); wErr != nil {
								_ = pw.CloseWithError(wErr)
								scanCh <- scanRes{err: wErr}
								return
							}
							break
						}
						continue
					}
					if len(pendingBlanks) > 0 {
						if wErr := flushBlanks(true); wErr != nil {
							_ = pw.CloseWithError(wErr)
							scanCh <- scanRes{err: wErr}
							return
						}
					}
					unesc := unescapeMboxRDLine([]byte(line))
					if _, wErr := pw.Write(unesc); wErr != nil {
						_ = pw.CloseWithError(wErr)
						scanCh <- scanRes{err: wErr}
						return
					}
				}
				if errors.Is(err, io.EOF) {
					if len(pendingBlanks) > 0 {
						if wErr := flushBlanks(true); wErr != nil {
							_ = pw.CloseWithError(wErr)
							scanCh <- scanRes{err: wErr}
							return
						}
					}
					break
				}
				if err != nil {
					_ = pw.CloseWithError(err)
					scanCh <- scanRes{err: err}
					return
				}
			}
			_ = pw.Close()
			scanCh <- scanRes{nextFrom: nextFrom}
		}()

		env := RawMessageEnvelope{
			RemoteFolderID: sourceName,
			RemoteUID:      seq,
			RemoteMsgID:    fmt.Sprintf("%s#%d", sourceName, seq),
			InternalDate:   envTime,
			EnvelopeSender: envSender,
		}
		cbErr := onMessage(ctx, env, pr)
		_, _ = io.Copy(io.Discard, pr)
		_ = pr.Close()
		sr := <-scanCh
		if cbErr != nil {
			return cbErr
		}
		if sr.err != nil {
			return sr.err
		}
		res.FetchedCount++
		curFromLine = sr.nextFrom
	}
	return nil
}

func isMboxSeparator(line string) bool {
	return strings.HasPrefix(line, "From ") && len(line) > 10
}

func unescapeMboxRDLine(line []byte) []byte {
	i := 0
	for i < len(line) && line[i] == '>' {
		i++
	}
	if i > 0 && bytes.HasPrefix(line[i:], []byte("From ")) {
		return line[1:]
	}
	return line
}

func parseMboxFromLine(line string) (string, time.Time) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(line, "From "))
	sender, rest, ok := strings.Cut(trimmed, " ")
	if !ok {
		return "", time.Now().UTC()
	}
	rest = strings.TrimSpace(rest)
	for _, layout := range []string{time.ANSIC, time.UnixDate, time.RFC1123Z, time.RFC3339} {
		if t, err := time.Parse(layout, rest); err == nil {
			return strings.ToLower(sender), t.UTC()
		}
	}
	return strings.ToLower(sender), time.Now().UTC()
}
