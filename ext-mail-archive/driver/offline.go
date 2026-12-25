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

// ErrPSTOutOfProcessRequired enforces Decision 4A (zero GPL libpst linking in Go binary).
var ErrPSTOutOfProcessRequired = errors.New("offline_import: .pst/.ost files must be converted out-of-process to standard .eml or .mbox before import (zero-GPL boundary)")

// OfflineImportDriver implements MailSourceDriver for cold-start bulk imports of
// standard .eml files, directories, .zip/.tar.gz archives, and .mbox (MBOXO/MBOXRD) streams.
type OfflineImportDriver struct{}

func NewOfflineImportDriver() *OfflineImportDriver { return &OfflineImportDriver{} }

func (d *OfflineImportDriver) Name() string { return "offline_import" }

func (d *OfflineImportDriver) Probe(_ context.Context, acc storage.MailAccount, _ *TransientCreds) (*ProbeResult, error) {
	p, _ := acc.Config["import_path"].(string)
	if strings.TrimSpace(p) == "" {
		return &ProbeResult{OK: false, Message: "import_path is required"}, errors.New("offline_import: import_path is required")
	}
	low := strings.ToLower(p)
	if strings.HasSuffix(low, ".pst") || strings.HasSuffix(low, ".ost") {
		return &ProbeResult{OK: false, Message: ErrPSTOutOfProcessRequired.Error()}, ErrPSTOutOfProcessRequired
	}
	if _, err := os.Stat(p); err != nil {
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
	res := &SyncWindowResult{}
	info, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	switch {
	case info.IsDir():
		err = importDirectory(ctx, p, onMessage, res)
	case strings.HasSuffix(low, ".mbox") || strings.HasSuffix(low, ".mbx"):
		f, oErr := os.Open(p)
		if oErr != nil {
			return nil, oErr
		}
		defer f.Close()
		err = StreamMBOX(ctx, filepath.Base(p), f, onMessage, res)
	case strings.HasSuffix(low, ".eml"):
		err = importSingleEML(ctx, p, onMessage, res)
	case strings.HasSuffix(low, ".zip"):
		err = importZipEMLs(ctx, p, onMessage, res)
	case strings.HasSuffix(low, ".tar.gz") || strings.HasSuffix(low, ".tgz"):
		err = importTarGzEMLs(ctx, p, onMessage, res)
	default:
		return nil, fmt.Errorf("offline_import: unsupported archive extension %q", filepath.Ext(p))
	}
	if err != nil {
		return res, err
	}
	res.BackfillDone = true
	return res, nil
}

func importSingleEML(
	ctx context.Context,
	path string,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	res *SyncWindowResult,
) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	env := RawMessageEnvelope{
		RemoteFolderID: filepath.Dir(path),
		RemoteMsgID:    filepath.Base(path),
		InternalDate:   info.ModTime().UTC(),
		SizeBytes:      info.Size(),
	}
	if err := onMessage(ctx, env, f); err != nil {
		return err
	}
	res.FetchedCount++
	return nil
}

func importDirectory(
	ctx context.Context,
	root string,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	res *SyncWindowResult,
) error {
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		low := strings.ToLower(d.Name())
		switch {
		case strings.HasSuffix(low, ".pst") || strings.HasSuffix(low, ".ost"):
			return ErrPSTOutOfProcessRequired
		case strings.HasSuffix(low, ".eml"):
			return importSingleEML(ctx, p, onMessage, res)
		case strings.HasSuffix(low, ".mbox"):
			f, oErr := os.Open(p)
			if oErr != nil {
				return oErr
			}
			defer f.Close()
			return StreamMBOX(ctx, d.Name(), f, onMessage, res)
		default:
			return nil
		}
	})
}

func importZipEMLs(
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
	const maxOfflineMsgBytes int64 = 128 << 20
	for _, f := range zr.File {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if f.FileInfo().IsDir() || !strings.HasSuffix(strings.ToLower(f.Name), ".eml") {
			continue
		}
		if f.UncompressedSize64 > uint64(maxOfflineMsgBytes) {
			return fmt.Errorf("offline_import: zip entry %q exceeds 128 MiB limit", filepath.Base(f.Name))
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		env := RawMessageEnvelope{
			RemoteFolderID: filepath.Base(zipPath),
			RemoteMsgID:    filepath.Base(f.Name),
			InternalDate:   f.Modified.UTC(),
			SizeBytes:      int64(f.UncompressedSize64),
		}
		cbErr := onMessage(ctx, env, io.LimitReader(rc, maxOfflineMsgBytes+1))
		_ = rc.Close()
		if cbErr != nil {
			return cbErr
		}
		res.FetchedCount++
	}
	return nil
}

func importTarGzEMLs(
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
		env := RawMessageEnvelope{
			RemoteFolderID: filepath.Base(tgzPath),
			RemoteMsgID:    hdr.Name,
			InternalDate:   hdr.ModTime.UTC(),
			SizeBytes:      hdr.Size,
		}
		if err := onMessage(ctx, env, tr); err != nil {
			return err
		}
		res.FetchedCount++
	}
}

// StreamMBOX streams an MBOXO / MBOXRD file message-by-message via io.Pipe (bounded RAM,
// never loads the whole .mbox into memory) and unescapes MBOXRD `>From ` lines.
func StreamMBOX(
	ctx context.Context,
	sourceName string,
	r io.Reader,
	onMessage func(ctx context.Context, env RawMessageEnvelope, rawStream io.Reader) error,
	res *SyncWindowResult,
) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var seq uint64

	// Advance to first "From " separator line.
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
			var pendingBlank bool
			for {
				line, err := br.ReadString('\n')
				if len(line) > 0 {
					if isMboxSeparator(line) {
						nextFrom = line
						break
					}
					// In MBOX format, one blank line often precedes the next "From " separator.
					if pendingBlank {
						if _, wErr := pw.Write([]byte("\n")); wErr != nil {
							_ = pw.CloseWithError(wErr)
							scanCh <- scanRes{err: wErr}
							return
						}
						pendingBlank = false
					}
					if line == "\n" || line == "\r\n" {
						pendingBlank = true
						if errors.Is(err, io.EOF) {
							break
						}
						continue
					}
					// Unescape MBOXRD ">From " / ">>From " quoting (strip one leading '>').
					unesc := unescapeMboxRDLine([]byte(line))
					if _, wErr := pw.Write(unesc); wErr != nil {
						_ = pw.CloseWithError(wErr)
						scanCh <- scanRes{err: wErr}
						return
					}
				}
				if errors.Is(err, io.EOF) {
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
