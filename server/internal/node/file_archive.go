package node

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bodgit/sevenzip"
	"github.com/klauspost/compress/zstd"
	"github.com/nwaples/rardecode/v2"
	"github.com/ulikunitz/xz"

	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/localpath"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func init() {
	nodeRPC(proto.MethodFileArchiveList, (*Node).archiveList)
	nodeRPC(proto.MethodFileArchiveEntry, (*Node).archiveEntry)
}

// Configurable safety bounds for archive inspection and single-entry streaming.
// Tests may override these temporarily to exercise limit enforcement without allocating large fixtures.
var (
	archiveMaxEntries        = proto.ArchiveMaxEntries
	archiveMaxEntryBytes     = int64(proto.ArchiveMaxEntryBytes)
	archiveMaxTotalReadBytes = int64(proto.ArchiveMaxTotalReadBytes)
	archiveStreamTTL         = 30 * time.Second
	maxArchiveStreams        = 8
)

const (
	maxArchiveLinkTargetBytes = 512
	archiveDecoderMaxMemory   = 64 << 20
	zipMethodWinZipAES        = 99
)

var (
	errArchiveTotalReadLimit = errors.New("archive decompressed read limit exceeded")
	errArchiveEntrySizeLimit = errors.New("archive entry size limit exceeded")
	multiVolumeExtRe         = lazyre.New(`(?i)\.(?:part\d+\.rar|r\d{2}|z\d{2}|(?:7z|zip)\.\d{3})$`)
)

func errArchiveUnsupported(msg string) error {
	return &rpc.Error{Code: proto.CodeArchiveUnsupported, Message: msg}
}

func errArchiveEncrypted(msg string) error {
	return &rpc.Error{Code: proto.CodeArchiveEncrypted, Message: msg}
}

func errArchiveCorrupt(msg string) error {
	return &rpc.Error{Code: proto.CodeArchiveCorrupt, Message: msg}
}

func errArchiveTooLarge(msg string) error {
	return &rpc.Error{Code: proto.CodeArchiveTooLarge, Message: msg}
}

func errArchiveSymlink(msg string) error {
	return &rpc.Error{Code: proto.CodeArchiveSymlink, Message: msg}
}

func errArchiveInvalidEntry(msg string) error {
	return &rpc.Error{Code: proto.CodeArchiveInvalidEntry, Message: msg}
}

// archiveList handles file.archive_list: inspects an archive directly on this computer without extracting anything to
// disk, returning a display-only entry list plus format and revision metadata.
func (n *Node) archiveList(ctx context.Context, req proto.ArchiveListRequest) (*proto.ArchiveListResponse, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, errArchiveInvalidEntry("archive path is required")
	}
	resolved, f, st, err := n.openRegular(req.Path, req.Cwd)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	format, err := detectArchiveFormat(filepath.Base(resolved))
	if err != nil {
		return nil, err
	}
	revision := fileRevision(st)

	var entries []proto.ArchiveEntry
	var unsafeCount int
	switch format {
	case "zip":
		entries, unsafeCount, err = listZipArchive(ctx, f, st.Size())
	case "tar":
		entries, unsafeCount, err = listTarArchive(ctx, f)
	case "tar.gz", "tar.bz2", "tar.xz", "tar.zst":
		entries, unsafeCount, err = listCompressedTarArchive(ctx, f, format)
	case "7z":
		entries, unsafeCount, err = listSevenZipArchive(ctx, f, st.Size())
	case "rar":
		entries, unsafeCount, err = listRarArchive(ctx, f)
	case "gz", "bz2", "xz", "zst":
		entries, err = listSingleCompressedArchive(f, filepath.Base(resolved), format, st)
	default:
		return nil, errArchiveUnsupported("this archive format is not supported")
	}
	if err != nil {
		return nil, err
	}
	if after, statErr := f.Stat(); statErr != nil || !sameFileRead(st, after) {
		return nil, errFileChanged
	}
	if entries == nil {
		entries = []proto.ArchiveEntry{}
	}
	return &proto.ArchiveListResponse{
		Path:          resolved,
		Name:          filepath.Base(resolved),
		Format:        format,
		Size:          st.Size(),
		Revision:      revision,
		Entries:       entries,
		TotalEntries:  len(entries),
		UnsafeEntries: unsafeCount,
		MaxEntryBytes: archiveMaxEntryBytes,
	}, nil
}

// archiveEntry handles file.archive_entry: streams a single regular file entry from an archive in bounded chunks.
func (n *Node) archiveEntry(ctx context.Context, req proto.ArchiveEntryRequest) (*proto.ArchiveEntryChunk, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, errArchiveInvalidEntry("archive path is required")
	}
	wantEntry, ok := validateRequestedEntry(req.Entry)
	if !ok {
		return nil, errArchiveInvalidEntry("invalid archive entry path")
	}
	if req.Offset < 0 || req.Length < 0 || req.Length > proto.ArchiveEntryChunkBytes {
		return nil, errArchiveInvalidEntry("invalid chunk range")
	}
	wantLen := req.Length
	if wantLen == 0 && req.Offset > 0 {
		wantLen = proto.ArchiveEntryChunkBytes
	}

	// Fast path: continue from an open in-memory cursor for sequential reads (including offset 0 after a length=0 probe),
	// verifying the path and on-disk revision still match what opened the cursor.
	if req.StreamID != "" && req.Revision != "" {
		if resolved := n.resolvePath(req.Path, req.Cwd); resolved != "" {
			if _, st, err := n.statSafe(resolved); err == nil && st.Mode().IsRegular() && fileRevision(st) == req.Revision {
				if stream := n.archiveStreams.take(req.StreamID, resolved, req.Revision, wantEntry, req.Offset); stream != nil {
					return n.readArchiveStreamChunk(stream, wantLen)
				}
			} else {
				n.archiveStreams.discard(req.StreamID, resolved, req.Revision, wantEntry)
			}
		}
	}

	resolved, f, st, err := n.openRegular(req.Path, req.Cwd)
	if err != nil {
		return nil, err
	}
	revision := fileRevision(st)
	if req.Revision != "" && req.Revision != revision {
		f.Close()
		return nil, errFileChanged
	}
	format, err := detectArchiveFormat(filepath.Base(resolved))
	if err != nil {
		f.Close()
		return nil, err
	}

	stream, err := openArchiveEntryStream(ctx, f, resolved, revision, st, format, wantEntry)
	if err != nil {
		f.Close()
		return nil, err
	}
	// Transfer ownership of f to stream.closers; if anything below fails, stream.close() closes everything.
	if req.Offset > 0 {
		if err := stream.skipTo(req.Offset); err != nil {
			stream.close()
			return nil, err
		}
	}
	return n.readArchiveStreamChunk(stream, wantLen)
}

func (n *Node) readArchiveStreamChunk(s *archiveStream, wantLen int) (*proto.ArchiveEntryChunk, error) {
	// Metadata-only probe (offset 0, length 0): sniff MIME from leading bytes without consuming them from the stream.
	if wantLen == 0 {
		if err := s.ensureMime(); err != nil {
			s.close()
			return nil, err
		}
		eof := len(s.pending) == 0 && s.eof
		chunk := &proto.ArchiveEntryChunk{
			Path:      s.path,
			Entry:     s.entry,
			Name:      s.name,
			Size:      s.size,
			SizeKnown: s.sizeKnown,
			Mime:      s.mime,
			Modified:  s.modified,
			Revision:  s.revision,
			Offset:    0,
			EOF:       eof,
		}
		if eof {
			s.close()
			return chunk, nil
		}
		chunk.StreamID = n.archiveStreams.put(s)
		return chunk, nil
	}

	if s.offset == 0 {
		if err := s.ensureMime(); err != nil {
			s.close()
			return nil, err
		}
	}

	startOffset := s.offset
	data, eof, err := s.readChunk(wantLen)
	if err != nil {
		s.close()
		return nil, err
	}
	if eof && !s.sizeKnown {
		s.size = s.offset
		s.sizeKnown = true
	}
	chunk := &proto.ArchiveEntryChunk{
		Path:      s.path,
		Entry:     s.entry,
		Name:      s.name,
		Size:      s.size,
		SizeKnown: s.sizeKnown,
		Mime:      s.mime,
		Modified:  s.modified,
		Revision:  s.revision,
		Offset:    startOffset,
		Data:      data,
		EOF:       eof,
	}
	if eof {
		s.close()
		return chunk, nil
	}
	chunk.StreamID = n.archiveStreams.put(s)
	return chunk, nil
}

// ── format detection and path hygiene ─────────────────────

func detectArchiveFormat(baseName string) (string, error) {
	lower := strings.ToLower(strings.TrimSpace(baseName))
	if multiVolumeExtRe.MatchString(lower) {
		return "", errArchiveUnsupported("multi-volume split archives are not supported")
	}
	switch {
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return "tar.gz", nil
	case strings.HasSuffix(lower, ".tar.bz2"), strings.HasSuffix(lower, ".tbz2"), strings.HasSuffix(lower, ".tbz"):
		return "tar.bz2", nil
	case strings.HasSuffix(lower, ".tar.xz"), strings.HasSuffix(lower, ".txz"):
		return "tar.xz", nil
	case strings.HasSuffix(lower, ".tar.zst"), strings.HasSuffix(lower, ".tzst"):
		return "tar.zst", nil
	case strings.HasSuffix(lower, ".zip"):
		return "zip", nil
	case strings.HasSuffix(lower, ".tar"):
		return "tar", nil
	case strings.HasSuffix(lower, ".7z"):
		return "7z", nil
	case strings.HasSuffix(lower, ".rar"):
		return "rar", nil
	case strings.HasSuffix(lower, ".gz"):
		return "gz", nil
	case strings.HasSuffix(lower, ".bz2"):
		return "bz2", nil
	case strings.HasSuffix(lower, ".xz"):
		return "xz", nil
	case strings.HasSuffix(lower, ".zst"):
		return "zst", nil
	default:
		return "", errArchiveUnsupported("this archive format is not supported")
	}
}

// cleanArchivePath normalizes an archive entry's path for safe display.
// Returns (cleanPath, isDirHint, ok). ok is false if the entry attempts path traversal, uses an absolute path,
// carries a Windows drive prefix, contains NUL bytes, or resolves to empty/".".
func cleanArchivePath(raw string) (clean string, dirHint bool, ok bool) {
	if raw == "" || strings.IndexByte(raw, 0) >= 0 {
		return "", false, false
	}
	s := strings.ReplaceAll(raw, "\\", "/")
	dirHint = strings.HasSuffix(s, "/")
	// Reject absolute paths and Windows drive-letter paths (e.g. /etc/passwd, C:/Windows/...).
	if strings.HasPrefix(s, "/") {
		return "", false, false
	}
	if len(s) >= 2 && localpath.IsWinDriveLetter(s[0]) && s[1] == ':' {
		return "", false, false
	}
	// Strip harmless leading "./" segments from archives created with `tar czf out.tgz .`.
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.TrimRight(s, "/")
	if s == "" || s == "." {
		// Root directory entry "." or "./" is harmless metadata, not traversal; caller skips it silently.
		return "", dirHint, true
	}
	parts := strings.Split(s, "/")
	kept := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", false, false
		}
		kept = append(kept, seg)
	}
	if len(kept) == 0 {
		return "", dirHint, true
	}
	return strings.Join(kept, "/"), dirHint, true
}

// validateRequestedEntry validates an entry path asked for by a client in file.archive_entry.
func validateRequestedEntry(raw string) (string, bool) {
	if raw == "" || strings.Contains(raw, "\\") || strings.IndexByte(raw, 0) >= 0 {
		return "", false
	}
	clean, dirHint, ok := cleanArchivePath(raw)
	if !ok || dirHint || clean == "" {
		return "", false
	}
	// Also reject unnormalized forms such as "./a.txt" or "a//b.txt" so entry identifiers stay canonical.
	if clean != raw {
		return "", false
	}
	return clean, true
}

func truncateLinkTarget(target string) string {
	target = strings.ReplaceAll(target, "\x00", "")
	if len(target) <= maxArchiveLinkTargetBytes {
		return target
	}
	return target[:maxArchiveLinkTargetBytes]
}

func validArchiveModTime(t time.Time) time.Time {
	if t.IsZero() || t.Unix() <= 0 {
		return time.Time{}
	}
	return t.UTC()
}

func entryMimeFromName(name string) string {
	m := fileMime(name, nil)
	if m == "application/octet-stream" {
		return ""
	}
	return m
}

func entryMimeFromHead(name string, head []byte) string {
	m := fileMime(name, head)
	if len(head) == 0 {
		if m != "" {
			return m
		}
		return "text/plain; charset=utf-8"
	}
	if (m == "" || strings.HasPrefix(m, "application/octet-stream")) &&
		bytes.IndexByte(head, 0) < 0 && utf8.Valid(trimPartialRune(head)) {
		return "text/plain; charset=utf-8"
	}
	if m == "" {
		return "application/octet-stream"
	}
	return m
}

// ── bounded reader against decompression bombs ────────────

type budgetReader struct {
	r     io.Reader
	read  int64
	limit int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	if b.read > b.limit {
		return 0, errArchiveTotalReadLimit
	}
	rem := b.limit - b.read + 1
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := b.r.Read(p)
	b.read += int64(n)
	if b.read > b.limit {
		return 0, errArchiveTotalReadLimit
	}
	return n, err
}

func mapArchiveReadErr(err error) error {
	if err == nil {
		return nil
	}
	var re *rpc.Error
	if errors.As(err, &re) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, errArchiveTotalReadLimit) {
		return errArchiveTooLarge("archive exceeds the maximum scan size limit")
	}
	if errors.Is(err, errArchiveEntrySizeLimit) {
		return errArchiveTooLarge(fmt.Sprintf("file exceeds the %d MB preview size limit", archiveMaxEntryBytes>>20))
	}
	var szErr *sevenzip.ReadError
	if errors.As(err, &szErr) && szErr.Encrypted {
		return errArchiveEncrypted("archive is encrypted and cannot be previewed")
	}
	if errors.Is(err, rardecode.ErrArchiveEncrypted) ||
		errors.Is(err, rardecode.ErrArchivedFileEncrypted) ||
		errors.Is(err, rardecode.ErrBadPassword) {
		return errArchiveEncrypted("archive is encrypted and cannot be previewed")
	}
	if errors.Is(err, rardecode.ErrMultiVolume) {
		return errArchiveUnsupported("multi-volume split archives are not supported")
	}
	if errors.Is(err, rardecode.ErrDictionaryTooLarge) {
		return errArchiveTooLarge("archive requires more memory than allowed for preview")
	}
	return errArchiveCorrupt("archive appears to be damaged or unreadable")
}

// ── listing implementations ───────────────────────────────

func listZipArchive(ctx context.Context, f *os.File, size int64) ([]proto.ArchiveEntry, int, error) {
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return nil, 0, errArchiveCorrupt("zip archive is damaged or unreadable")
	}
	entries := make([]proto.ArchiveEntry, 0, min(len(zr.File), archiveMaxEntries))
	seen := make(map[string]bool, min(len(zr.File), archiveMaxEntries))
	unsafeCount := 0
	for _, zf := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		clean, dirHint, ok := cleanArchivePath(zf.Name)
		if !ok {
			unsafeCount++
			continue
		}
		if clean == "" {
			continue
		}
		if seen[clean] {
			continue
		}
		if len(entries) >= archiveMaxEntries {
			return nil, 0, errArchiveTooLarge(fmt.Sprintf("archive has more than %d entries", archiveMaxEntries))
		}
		seen[clean] = true
		mode := zf.FileInfo().Mode()
		isSymlink := mode&fs.ModeSymlink != 0
		isDir := !isSymlink && (dirHint || mode.IsDir())
		encrypted := zf.Flags&0x1 != 0 || zf.Method == zipMethodWinZipAES

		entry := proto.ArchiveEntry{
			Path:      clean,
			Name:      path.Base(clean),
			IsDir:     isDir,
			SizeKnown: true,
			ModTime:   validArchiveModTime(zf.Modified),
			Encrypted: encrypted,
			Symlink:   isSymlink,
		}
		if !isDir && !isSymlink {
			entry.Size = int64(zf.UncompressedSize64)
			comp := int64(zf.CompressedSize64)
			entry.CompressedSize = &comp
			entry.Mime = entryMimeFromName(entry.Name)
		}
		if isSymlink && !encrypted && zf.UncompressedSize64 <= maxArchiveLinkTargetBytes {
			if rc, openErr := zf.Open(); openErr == nil {
				target, _ := io.ReadAll(io.LimitReader(rc, maxArchiveLinkTargetBytes))
				_ = rc.Close()
				entry.LinkTarget = truncateLinkTarget(string(target))
			}
		}
		entries = append(entries, entry)
	}
	return entries, unsafeCount, nil
}

func openDecompressor(f *os.File, format string) (io.Reader, []io.Closer, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}
	switch format {
	case "tar.gz", "gz":
		gr, err := gzip.NewReader(f)
		if err != nil {
			return nil, nil, errArchiveCorrupt("gzip archive is damaged or unreadable")
		}
		return gr, []io.Closer{gr}, nil
	case "tar.bz2", "bz2":
		var hdr [3]byte
		n, err := io.ReadFull(f, hdr[:])
		if err != nil || n < 3 || hdr[0] != 'B' || hdr[1] != 'Z' || hdr[2] != 'h' {
			return nil, nil, errArchiveCorrupt("bzip2 archive is damaged or unreadable")
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, nil, err
		}
		return bzip2.NewReader(f), nil, nil
	case "tar.xz", "xz":
		xr, err := xz.ReaderConfig{DictCap: archiveDecoderMaxMemory}.NewReader(f)
		if err != nil {
			return nil, nil, errArchiveCorrupt("xz archive is damaged or unreadable")
		}
		return xr, nil, nil
	case "tar.zst", "zst":
		var hdr [4]byte
		if _, err := io.ReadFull(f, hdr[:]); err != nil || !validZstdMagic(hdr[:]) {
			return nil, nil, errArchiveCorrupt("zstd archive is damaged or unreadable")
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, nil, err
		}
		zr, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(archiveDecoderMaxMemory))
		if err != nil {
			return nil, nil, errArchiveCorrupt("zstd archive is damaged or unreadable")
		}
		return zr, []io.Closer{zstdCloser{zr}}, nil
	default:
		return nil, nil, errArchiveUnsupported("this archive format is not supported")
	}
}

type zstdCloser struct{ *zstd.Decoder }

func (z zstdCloser) Close() error {
	z.Decoder.Close()
	return nil
}

func validZstdMagic(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	// Standard zstd frame magic 0xFD2FB528 (little-endian: 28 B5 2F FD).
	if b[0] == 0x28 && b[1] == 0xb5 && b[2] == 0x2f && b[3] == 0xfd {
		return true
	}
	// Skippable zstd frame magic 0x184D2A50..0x184D2A5F (little-endian).
	return b[0] >= 0x50 && b[0] <= 0x5f && b[1] == 0x2a && b[2] == 0x4d && b[3] == 0x18
}

func listCompressedTarArchive(ctx context.Context, f *os.File, format string) ([]proto.ArchiveEntry, int, error) {
	decomp, closers, err := openDecompressor(f, format)
	if err != nil {
		return nil, 0, err
	}
	defer closeAll(closers)
	return listTarArchive(ctx, decomp)
}

func listTarArchive(ctx context.Context, r io.Reader) ([]proto.ArchiveEntry, int, error) {
	br := &budgetReader{r: r, limit: archiveMaxTotalReadBytes}
	tr := tar.NewReader(br)
	entries := make([]proto.ArchiveEntry, 0, 64)
	seen := make(map[string]bool)
	unsafeCount := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, 0, mapArchiveReadErr(err)
		}
		if hdr.Size < 0 {
			return nil, 0, errArchiveCorrupt("tar archive has an invalid entry size")
		}
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			continue
		case tar.TypeReg, tar.TypeRegA, tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
		default:
			// Character devices, block devices, FIFOs are not regular previewable entries.
			continue
		}
		clean, dirHint, ok := cleanArchivePath(hdr.Name)
		if !ok {
			unsafeCount++
			continue
		}
		if clean == "" {
			continue
		}
		if seen[clean] {
			continue
		}
		if len(entries) >= archiveMaxEntries {
			return nil, 0, errArchiveTooLarge(fmt.Sprintf("archive has more than %d entries", archiveMaxEntries))
		}
		seen[clean] = true
		isSymlink := hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink
		isDir := !isSymlink && (hdr.Typeflag == tar.TypeDir || dirHint)
		entry := proto.ArchiveEntry{
			Path:      clean,
			Name:      path.Base(clean),
			IsDir:     isDir,
			SizeKnown: true,
			ModTime:   validArchiveModTime(hdr.ModTime),
			Symlink:   isSymlink,
		}
		if isSymlink {
			entry.LinkTarget = truncateLinkTarget(hdr.Linkname)
		} else if !isDir {
			entry.Size = hdr.Size
			entry.Mime = entryMimeFromName(entry.Name)
		}
		entries = append(entries, entry)
	}
	return entries, unsafeCount, nil
}

func listSevenZipArchive(ctx context.Context, f *os.File, size int64) ([]proto.ArchiveEntry, int, error) {
	zr, err := sevenzip.NewReader(f, size)
	if err != nil {
		return nil, 0, mapArchiveReadErr(err)
	}
	entries := make([]proto.ArchiveEntry, 0, min(len(zr.File), archiveMaxEntries))
	seen := make(map[string]bool, min(len(zr.File), archiveMaxEntries))
	unsafeCount := 0
	for _, zf := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		clean, dirHint, ok := cleanArchivePath(zf.Name)
		if !ok {
			unsafeCount++
			continue
		}
		if clean == "" {
			continue
		}
		if seen[clean] {
			continue
		}
		if len(entries) >= archiveMaxEntries {
			return nil, 0, errArchiveTooLarge(fmt.Sprintf("archive has more than %d entries", archiveMaxEntries))
		}
		seen[clean] = true
		fi := zf.FileInfo()
		mode := fi.Mode()
		isSymlink := mode&fs.ModeSymlink != 0
		isDir := !isSymlink && (fi.IsDir() || dirHint)
		entry := proto.ArchiveEntry{
			Path:      clean,
			Name:      path.Base(clean),
			IsDir:     isDir,
			SizeKnown: true,
			ModTime:   validArchiveModTime(zf.Modified),
			Symlink:   isSymlink,
		}
		if !isDir && !isSymlink {
			entry.Size = int64(zf.UncompressedSize)
			entry.Mime = entryMimeFromName(entry.Name)
		}
		entries = append(entries, entry)
	}
	return entries, unsafeCount, nil
}

func listRarArchive(ctx context.Context, f *os.File) ([]proto.ArchiveEntry, int, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}
	rr, err := rardecode.NewReader(f, rardecode.MaxDictionarySize(archiveDecoderMaxMemory))
	if err != nil {
		return nil, 0, mapArchiveReadErr(err)
	}
	entries := make([]proto.ArchiveEntry, 0, 64)
	seen := make(map[string]bool)
	unsafeCount := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		hdr, err := rr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, 0, mapArchiveReadErr(err)
		}
		clean, dirHint, ok := cleanArchivePath(hdr.Name)
		if !ok {
			unsafeCount++
			continue
		}
		if clean == "" {
			continue
		}
		if seen[clean] {
			continue
		}
		if len(entries) >= archiveMaxEntries {
			return nil, 0, errArchiveTooLarge(fmt.Sprintf("archive has more than %d entries", archiveMaxEntries))
		}
		seen[clean] = true
		isSymlink := hdr.LinkType != rardecode.LinkTypeNone || hdr.Mode()&fs.ModeSymlink != 0
		isDir := !isSymlink && (hdr.IsDir || dirHint)
		entry := proto.ArchiveEntry{
			Path:      clean,
			Name:      path.Base(clean),
			IsDir:     isDir,
			SizeKnown: !hdr.UnKnownSize,
			ModTime:   validArchiveModTime(hdr.ModificationTime),
			Encrypted: hdr.Encrypted || hdr.HeaderEncrypted,
			Symlink:   isSymlink,
		}
		if isSymlink {
			entry.SizeKnown = true
			entry.LinkTarget = truncateLinkTarget(hdr.LinkTarget)
		} else if !isDir {
			if !hdr.UnKnownSize {
				entry.Size = hdr.UnPackedSize
			}
			if hdr.PackedSize >= 0 {
				comp := hdr.PackedSize
				entry.CompressedSize = &comp
			}
			entry.Mime = entryMimeFromName(entry.Name)
		} else {
			entry.SizeKnown = true
		}
		entries = append(entries, entry)
	}
	return entries, unsafeCount, nil
}

func singleCompressedInnerName(archiveBase, format string, headerName string) string {
	if headerName != "" {
		base := path.Base(strings.ReplaceAll(headerName, "\\", "/"))
		if clean, dirHint, ok := cleanArchivePath(base); ok && !dirHint && clean != "" && !strings.Contains(clean, "/") {
			return clean
		}
	}
	suffix := "." + format
	lower := strings.ToLower(archiveBase)
	if strings.HasSuffix(lower, suffix) {
		if trimmed := archiveBase[:len(archiveBase)-len(suffix)]; trimmed != "" && trimmed != "." && trimmed != ".." {
			return trimmed
		}
	}
	return "content"
}

func listSingleCompressedArchive(f *os.File, archiveBase, format string, st os.FileInfo) ([]proto.ArchiveEntry, error) {
	var headerName string
	var modTime time.Time
	switch format {
	case "gz":
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		gr, err := gzip.NewReader(f)
		if err != nil {
			return nil, errArchiveCorrupt("gzip archive is damaged or unreadable")
		}
		headerName = gr.Header.Name
		modTime = gr.Header.ModTime
		_ = gr.Close()
	case "bz2", "xz", "zst":
		decomp, closers, err := openDecompressor(f, format)
		if err != nil {
			return nil, err
		}
		var probe [1]byte
		_, readErr := decomp.Read(probe[:])
		closeAll(closers)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, mapArchiveReadErr(readErr)
		}
		modTime = st.ModTime()
	default:
		return nil, errArchiveUnsupported("this archive format is not supported")
	}
	if modTime.IsZero() {
		modTime = st.ModTime()
	}
	inner := singleCompressedInnerName(archiveBase, format, headerName)
	comp := st.Size()
	return []proto.ArchiveEntry{{
		Path:           inner,
		Name:           inner,
		IsDir:          false,
		Size:           0,
		SizeKnown:      false,
		CompressedSize: &comp,
		ModTime:        validArchiveModTime(modTime),
		Mime:           entryMimeFromName(inner),
	}}, nil
}

// ── single-entry streaming ────────────────────────────────

type archiveStream struct {
	id        proto.ArchiveStreamID
	path      string
	revision  string
	entry     string
	name      string
	size      int64
	sizeKnown bool
	mime      string
	modified  time.Time
	offset    int64
	maxBytes  int64
	reader    io.Reader
	pending   []byte
	eof       bool
	closers   []io.Closer
	lastUsed  time.Time
}

func (s *archiveStream) close() {
	closeAll(s.closers)
	s.closers = nil
}

func closeAll(closers []io.Closer) {
	for i := len(closers) - 1; i >= 0; i-- {
		if closers[i] != nil {
			_ = closers[i].Close()
		}
	}
}

func (s *archiveStream) ensureMime() error {
	if s.mime != "" {
		return nil
	}
	// Read up to sniffBytes (512 B) so MIME sniffing works consistently with file.read, keeping those bytes in pending.
	buf := make([]byte, sniffBytes)
	n, err := s.readRaw(buf)
	if n > 0 {
		s.pending = append(s.pending, buf[:n]...)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return mapArchiveReadErr(err)
	}
	if errors.Is(err, io.EOF) {
		s.eof = true
	}
	s.mime = entryMimeFromHead(s.name, s.pending)
	return nil
}

// readRaw reads up to len(dst) bytes from s.reader, enforcing s.maxBytes against decompressed output beyond the cap.
func (s *archiveStream) readRaw(dst []byte) (int, error) {
	if s.eof {
		return 0, io.EOF
	}
	total := 0
	for total < len(dst) {
		n, err := s.reader.Read(dst[total:])
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.eof = true
				return total, io.EOF
			}
			return total, err
		}
	}
	return total, nil
}

func (s *archiveStream) skipTo(target int64) error {
	if target > s.maxBytes {
		return errArchiveTooLarge(fmt.Sprintf("file exceeds the %d MB preview size limit", s.maxBytes>>20))
	}
	if s.offset == 0 {
		if err := s.ensureMime(); err != nil {
			return err
		}
	}
	for s.offset < target {
		rem := target - s.offset
		if len(s.pending) > 0 {
			take := int(min(rem, int64(len(s.pending))))
			s.pending = s.pending[take:]
			s.offset += int64(take)
			continue
		}
		buf := make([]byte, int(min(rem, 32<<10)))
		n, err := s.readRaw(buf)
		s.offset += int64(n)
		if errors.Is(err, io.EOF) {
			if s.offset < target {
				return errArchiveInvalidEntry("offset is outside the archive entry")
			}
			return nil
		}
		if err != nil {
			return mapArchiveReadErr(err)
		}
	}
	return nil
}

func (s *archiveStream) readChunk(wantLen int) ([]byte, bool, error) {
	out := make([]byte, 0, wantLen)
	if len(s.pending) > 0 {
		take := min(wantLen, len(s.pending))
		out = append(out, s.pending[:take]...)
		s.pending = s.pending[take:]
		s.offset += int64(take)
	}
	if len(out) < wantLen && !s.eof {
		buf := make([]byte, wantLen-len(out))
		n, err := s.readRaw(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
			s.offset += int64(n)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, mapArchiveReadErr(err)
		}
	}
	if s.offset > s.maxBytes {
		return nil, false, errArchiveTooLarge(fmt.Sprintf("file exceeds the %d MB preview size limit", s.maxBytes>>20))
	}
	// Probe one lookahead byte when not yet at EOF so exact-boundary reads report eof=true immediately and catch
	// a single-byte overflow past maxBytes.
	if len(s.pending) == 0 && !s.eof {
		var probe [1]byte
		n, err := s.readRaw(probe[:])
		if n > 0 {
			if s.offset+int64(n) > s.maxBytes {
				return nil, false, errArchiveTooLarge(fmt.Sprintf("file exceeds the %d MB preview size limit", s.maxBytes>>20))
			}
			s.pending = append(s.pending, probe[:n]...)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, mapArchiveReadErr(err)
		}
	}
	eof := s.eof && len(s.pending) == 0
	return out, eof, nil
}

type entrySizeGuardReader struct {
	r     io.Reader
	read  int64
	limit int64
}

func (g *entrySizeGuardReader) Read(p []byte) (int, error) {
	if g.read > g.limit {
		return 0, errArchiveEntrySizeLimit
	}
	rem := g.limit - g.read + 1
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := g.r.Read(p)
	g.read += int64(n)
	if g.read > g.limit {
		return 0, errArchiveEntrySizeLimit
	}
	return n, err
}

func openArchiveEntryStream(ctx context.Context, f *os.File, resolved, revision string, st os.FileInfo, format, wantEntry string) (*archiveStream, error) {
	switch format {
	case "zip":
		return openZipEntryStream(f, resolved, revision, st.Size(), wantEntry)
	case "tar":
		return openTarEntryStream(ctx, f, f, nil, resolved, revision, wantEntry)
	case "tar.gz", "tar.bz2", "tar.xz", "tar.zst":
		decomp, closers, err := openDecompressor(f, format)
		if err != nil {
			return nil, err
		}
		s, err := openTarEntryStream(ctx, f, decomp, closers, resolved, revision, wantEntry)
		if err != nil {
			closeAll(closers)
			return nil, err
		}
		return s, nil
	case "7z":
		return openSevenZipEntryStream(f, resolved, revision, st.Size(), wantEntry)
	case "rar":
		return openRarEntryStream(ctx, f, resolved, revision, wantEntry)
	case "gz", "bz2", "xz", "zst":
		return openSingleCompressedEntryStream(f, resolved, revision, st, format, wantEntry)
	default:
		return nil, errArchiveUnsupported("this archive format is not supported")
	}
}

func openZipEntryStream(f *os.File, resolved, revision string, size int64, wantEntry string) (*archiveStream, error) {
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return nil, errArchiveCorrupt("zip archive is damaged or unreadable")
	}
	for _, zf := range zr.File {
		clean, dirHint, ok := cleanArchivePath(zf.Name)
		if !ok || clean != wantEntry {
			continue
		}
		mode := zf.FileInfo().Mode()
		if mode&fs.ModeSymlink != 0 {
			return nil, errArchiveSymlink("symbolic links inside archives cannot be opened")
		}
		if dirHint || mode.IsDir() {
			return nil, errArchiveInvalidEntry("folders inside archives cannot be opened as files")
		}
		if zf.Flags&0x1 != 0 || zf.Method == zipMethodWinZipAES {
			return nil, errArchiveEncrypted("encrypted archive entries cannot be previewed")
		}
		if zf.UncompressedSize64 > uint64(archiveMaxEntryBytes) {
			return nil, errArchiveTooLarge(fmt.Sprintf("file exceeds the %d MB preview size limit", archiveMaxEntryBytes>>20))
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, errArchiveCorrupt("archive entry is damaged or uses an unsupported compression method")
		}
		guarded := &entrySizeGuardReader{r: rc, limit: archiveMaxEntryBytes}
		return &archiveStream{
			path:      resolved,
			revision:  revision,
			entry:     clean,
			name:      path.Base(clean),
			size:      int64(zf.UncompressedSize64),
			sizeKnown: true,
			modified:  zf.Modified,
			maxBytes:  archiveMaxEntryBytes,
			reader:    guarded,
			closers:   []io.Closer{f, rc},
		}, nil
	}
	return nil, errNotFound(wantEntry)
}

func openTarEntryStream(ctx context.Context, f *os.File, r io.Reader, extraClosers []io.Closer, resolved, revision, wantEntry string) (*archiveStream, error) {
	br := &budgetReader{r: r, limit: archiveMaxTotalReadBytes}
	tr := tar.NewReader(br)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, errNotFound(wantEntry)
		}
		if err != nil {
			return nil, mapArchiveReadErr(err)
		}
		if hdr.Size < 0 {
			return nil, errArchiveCorrupt("tar archive has an invalid entry size")
		}
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			continue
		case tar.TypeReg, tar.TypeRegA, tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
		default:
			continue
		}
		clean, dirHint, ok := cleanArchivePath(hdr.Name)
		if !ok || clean != wantEntry {
			continue
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			return nil, errArchiveSymlink("symbolic links inside archives cannot be opened")
		}
		if hdr.Typeflag == tar.TypeDir || dirHint {
			return nil, errArchiveInvalidEntry("folders inside archives cannot be opened as files")
		}
		if hdr.Size > archiveMaxEntryBytes {
			return nil, errArchiveTooLarge(fmt.Sprintf("file exceeds the %d MB preview size limit", archiveMaxEntryBytes>>20))
		}
		closers := append([]io.Closer{f}, extraClosers...)
		guarded := &entrySizeGuardReader{r: tr, limit: archiveMaxEntryBytes}
		return &archiveStream{
			path:      resolved,
			revision:  revision,
			entry:     clean,
			name:      path.Base(clean),
			size:      hdr.Size,
			sizeKnown: true,
			modified:  hdr.ModTime,
			maxBytes:  archiveMaxEntryBytes,
			reader:    guarded,
			closers:   closers,
		}, nil
	}
}

func openSevenZipEntryStream(f *os.File, resolved, revision string, size int64, wantEntry string) (*archiveStream, error) {
	zr, err := sevenzip.NewReader(f, size)
	if err != nil {
		return nil, mapArchiveReadErr(err)
	}
	streamPrefix := make(map[int]uint64)
	for _, zf := range zr.File {
		fi := zf.FileInfo()
		mode := fi.Mode()
		isSymlink := mode&fs.ModeSymlink != 0
		isDir := !isSymlink && fi.IsDir()
		if !isDir && !isSymlink {
			streamPrefix[zf.Stream] += zf.UncompressedSize
		}
		clean, dirHint, ok := cleanArchivePath(zf.Name)
		if !ok || clean != wantEntry {
			continue
		}
		if isSymlink {
			return nil, errArchiveSymlink("symbolic links inside archives cannot be opened")
		}
		if isDir || dirHint {
			return nil, errArchiveInvalidEntry("folders inside archives cannot be opened as files")
		}
		if zf.UncompressedSize > uint64(archiveMaxEntryBytes) {
			return nil, errArchiveTooLarge(fmt.Sprintf("file exceeds the %d MB preview size limit", archiveMaxEntryBytes>>20))
		}
		if streamPrefix[zf.Stream] > uint64(archiveMaxTotalReadBytes) {
			return nil, errArchiveTooLarge("archive exceeds the maximum scan size limit")
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, mapArchiveReadErr(err)
		}
		guarded := &entrySizeGuardReader{r: rc, limit: archiveMaxEntryBytes}
		return &archiveStream{
			path:      resolved,
			revision:  revision,
			entry:     clean,
			name:      path.Base(clean),
			size:      int64(zf.UncompressedSize),
			sizeKnown: true,
			modified:  zf.Modified,
			maxBytes:  archiveMaxEntryBytes,
			reader:    guarded,
			closers:   []io.Closer{f, rc},
		}, nil
	}
	return nil, errNotFound(wantEntry)
}

func openRarEntryStream(ctx context.Context, f *os.File, resolved, revision, wantEntry string) (*archiveStream, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	rr, err := rardecode.NewReader(f, rardecode.MaxDictionarySize(archiveDecoderMaxMemory))
	if err != nil {
		return nil, mapArchiveReadErr(err)
	}
	var scanned int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hdr, err := rr.Next()
		if errors.Is(err, io.EOF) {
			return nil, errNotFound(wantEntry)
		}
		if err != nil {
			return nil, mapArchiveReadErr(err)
		}
		if hdr.Solid && !hdr.UnKnownSize && hdr.UnPackedSize > 0 {
			scanned += hdr.UnPackedSize
			if scanned > archiveMaxTotalReadBytes {
				return nil, errArchiveTooLarge("archive exceeds the maximum scan size limit")
			}
		}
		clean, dirHint, ok := cleanArchivePath(hdr.Name)
		if !ok || clean != wantEntry {
			continue
		}
		if hdr.LinkType != rardecode.LinkTypeNone || hdr.Mode()&fs.ModeSymlink != 0 {
			return nil, errArchiveSymlink("symbolic links inside archives cannot be opened")
		}
		if hdr.IsDir || dirHint {
			return nil, errArchiveInvalidEntry("folders inside archives cannot be opened as files")
		}
		if hdr.Encrypted || hdr.HeaderEncrypted {
			return nil, errArchiveEncrypted("encrypted archive entries cannot be previewed")
		}
		if !hdr.UnKnownSize && hdr.UnPackedSize > archiveMaxEntryBytes {
			return nil, errArchiveTooLarge(fmt.Sprintf("file exceeds the %d MB preview size limit", archiveMaxEntryBytes>>20))
		}
		guarded := &entrySizeGuardReader{r: rr, limit: archiveMaxEntryBytes}
		return &archiveStream{
			path:      resolved,
			revision:  revision,
			entry:     clean,
			name:      path.Base(clean),
			size:      hdr.UnPackedSize,
			sizeKnown: !hdr.UnKnownSize,
			modified:  hdr.ModificationTime,
			maxBytes:  archiveMaxEntryBytes,
			reader:    guarded,
			closers:   []io.Closer{f},
		}, nil
	}
}

func openSingleCompressedEntryStream(f *os.File, resolved, revision string, st os.FileInfo, format, wantEntry string) (*archiveStream, error) {
	decomp, closers, err := openDecompressor(f, format)
	if err != nil {
		return nil, err
	}
	var headerName string
	modTime := st.ModTime()
	if gr, ok := decomp.(*gzip.Reader); ok {
		headerName = gr.Header.Name
		if !gr.Header.ModTime.IsZero() {
			modTime = gr.Header.ModTime
		}
	}
	inner := singleCompressedInnerName(filepath.Base(resolved), format, headerName)
	if inner != wantEntry {
		closeAll(closers)
		return nil, errNotFound(wantEntry)
	}
	allClosers := append([]io.Closer{f}, closers...)
	guarded := &entrySizeGuardReader{r: decomp, limit: archiveMaxEntryBytes}
	return &archiveStream{
		path:      resolved,
		revision:  revision,
		entry:     inner,
		name:      inner,
		size:      0,
		sizeKnown: false,
		modified:  modTime,
		maxBytes:  archiveMaxEntryBytes,
		reader:    guarded,
		closers:   allClosers,
	}, nil
}

// ── bounded in-memory cursor cache ────────────────────────

type archiveStreamCache struct {
	mu      sync.Mutex
	streams map[proto.ArchiveStreamID]*archiveStream
	timer   *time.Timer
}

func (c *archiveStreamCache) put(s *archiveStream) proto.ArchiveStreamID {
	var expired []*archiveStream
	c.mu.Lock()
	now := time.Now()
	if c.streams == nil {
		c.streams = make(map[proto.ArchiveStreamID]*archiveStream)
	}
	expired = c.evictLocked(now)
	if len(c.streams) >= maxArchiveStreams {
		var oldestKey proto.ArchiveStreamID
		var oldest *archiveStream
		for k, v := range c.streams {
			if oldest == nil || v.lastUsed.Before(oldest.lastUsed) {
				oldestKey, oldest = k, v
			}
		}
		if oldest != nil {
			delete(c.streams, oldestKey)
			expired = append(expired, oldest)
		}
	}
	if s.id == "" {
		var b [12]byte
		_, _ = rand.Read(b[:])
		s.id = proto.ArchiveStreamID(hex.EncodeToString(b[:]))
	}
	s.lastUsed = now
	c.streams[s.id] = s
	c.armTimerLocked()
	id := s.id
	c.mu.Unlock()
	for _, old := range expired {
		old.close()
	}
	return id
}

func (c *archiveStreamCache) take(id proto.ArchiveStreamID, path, revision, entry string, offset int64) *archiveStream {
	var expired []*archiveStream
	var found *archiveStream
	c.mu.Lock()
	now := time.Now()
	expired = c.evictLocked(now)
	if s, ok := c.streams[id]; ok {
		if s.path == path && s.revision == revision && s.entry == entry && s.offset == offset {
			delete(c.streams, id)
			found = s
		}
	}
	if len(c.streams) == 0 && c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()
	for _, old := range expired {
		old.close()
	}
	return found
}

func (c *archiveStreamCache) discard(id proto.ArchiveStreamID, path, revision, entry string) {
	if id == "" {
		return
	}
	var closed *archiveStream
	c.mu.Lock()
	if s, ok := c.streams[id]; ok && s.path == path && s.revision == revision && s.entry == entry {
		delete(c.streams, id)
		closed = s
		if len(c.streams) == 0 && c.timer != nil {
			c.timer.Stop()
			c.timer = nil
		}
	}
	c.mu.Unlock()
	if closed != nil {
		closed.close()
	}
}

func (c *archiveStreamCache) evictLocked(now time.Time) []*archiveStream {
	var expired []*archiveStream
	for k, s := range c.streams {
		if now.Sub(s.lastUsed) >= archiveStreamTTL {
			delete(c.streams, k)
			expired = append(expired, s)
		}
	}
	return expired
}

func (c *archiveStreamCache) armTimerLocked() {
	if c.timer != nil || len(c.streams) == 0 {
		return
	}
	var earliest time.Time
	for _, s := range c.streams {
		exp := s.lastUsed.Add(archiveStreamTTL)
		if earliest.IsZero() || exp.Before(earliest) {
			earliest = exp
		}
	}
	wait := max(time.Until(earliest), 0)
	var t *time.Timer
	t = time.AfterFunc(wait, func() {
		var expired []*archiveStream
		c.mu.Lock()
		if c.timer != t {
			c.mu.Unlock()
			return
		}
		c.timer = nil
		expired = c.evictLocked(time.Now())
		c.armTimerLocked()
		c.mu.Unlock()
		for _, old := range expired {
			old.close()
		}
	})
	c.timer = t
}

func (c *archiveStreamCache) closeAll() {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	all := make([]*archiveStream, 0, len(c.streams))
	for k, s := range c.streams {
		all = append(all, s)
		delete(c.streams, k)
	}
	c.mu.Unlock()
	for _, s := range all {
		s.close()
	}
}
