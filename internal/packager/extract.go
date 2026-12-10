package packager

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/bodgit/sevenzip"
	"github.com/nwaples/rardecode/v2"

	"bookroom/internal/apperr"
)

const (
	MaxArchiveBytes     int64 = 512 << 20 // 512 MiB max extracted book
	MaxArchiveEntries   int   = 4096
	MaxCompressionRatio int64 = 100
)

// ExtractOptions configures single-book extraction from ZIP, RAR, or 7z archives.
type ExtractOptions struct {
	MaxBytes           int64
	MaxEntries         int
	MaxRatio           int64
	TranscodeTXTToUTF8 bool
}

// ExtractResult describes the extracted book file.
type ExtractResult struct {
	OriginalEntryName string
	Format            BookFormat
	SizeBytes         int64
}

type archiveCandidate struct {
	index  int
	name   string
	format BookFormat
	size   int64
	score  int
}

func normalizeExtractOptions(opts ExtractOptions) ExtractOptions {
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = MaxArchiveBytes
	}
	if opts.MaxEntries <= 0 {
		opts.MaxEntries = MaxArchiveEntries
	}
	if opts.MaxRatio <= 0 {
		opts.MaxRatio = MaxCompressionRatio
	}
	return opts
}

func errArchiveBomb(msg string) error {
	return apperr.New(422, "archive_bomb", msg)
}

func errArchiveEncrypted(msg string) error {
	return apperr.New(422, "archive_encrypted", msg)
}

func errArchiveNoBook(msg string) error {
	return apperr.New(422, "archive_no_book", msg)
}

// ExtractSingleBook extracts the highest-priority single book from a ZIP, RAR, or 7z archive
// to destPath while enforcing archive-bomb, symlink, path-traversal, and encryption guards.
func ExtractSingleBook(archivePath, archiveExt, destPath string, opts ExtractOptions) (ExtractResult, error) {
	opts = normalizeExtractOptions(opts)

	ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(archiveExt)), ".")
	if ext == "" {
		ext = strings.TrimPrefix(strings.ToLower(filepath.Ext(archivePath)), ".")
	}
	fileSink := func(r io.Reader, best archiveCandidate, maxRead int64) (int64, []byte, error) {
		n, copyErr := copyBoundedToFile(r, destPath, maxRead, best.format == TXT && opts.TranscodeTXTToUTF8)
		if copyErr != nil {
			_ = os.Remove(destPath)
			return 0, nil, copyErr
		}
		if valErr := ValidateBookFile(destPath, best.format); valErr != nil {
			_ = os.Remove(destPath)
			return 0, nil, valErr
		}
		return n, nil, nil
	}

	switch ext {
	case "zip":
		zr, err := zip.OpenReader(archivePath)
		if err != nil {
			return ExtractResult{}, apperr.Unsupported("corrupted or invalid ZIP archive")
		}
		defer zr.Close()
		res, _, err := extractZIPWithSink(&zr.Reader, opts, fileSink)
		return res, err
	case "rar":
		openRAR := func() (*rardecode.Reader, func() error, error) {
			rc, err := rardecode.OpenReader(archivePath)
			if err != nil {
				return nil, nil, err
			}
			return &rc.Reader, rc.Close, nil
		}
		res, _, err := extractRARWithSink(openRAR, opts, fileSink)
		return res, err
	case "7z":
		fi, err := os.Stat(archivePath)
		if err != nil {
			return ExtractResult{}, apperr.Unsupported("cannot stat 7z archive")
		}
		zr, err := sevenzip.OpenReader(archivePath)
		if err != nil {
			return ExtractResult{}, mapSevenZipError(err)
		}
		defer zr.Close()
		res, _, err := extractSevenZipWithSink(&zr.Reader, fi.Size(), opts, fileSink)
		return res, err
	default:
		return ExtractResult{}, apperr.Unsupported("unsupported archive format: " + ext)
	}
}

// ExtractSingleBookBytes extracts the highest-priority single book from an in-memory ZIP, RAR, or 7z archive.
func ExtractSingleBookBytes(data []byte, archiveExt string, opts ExtractOptions) (ExtractResult, []byte, error) {
	opts = normalizeExtractOptions(opts)
	memSink := func(r io.Reader, best archiveCandidate, maxRead int64) (int64, []byte, error) {
		var buf bytes.Buffer
		n, err := copyBoundedToWriter(r, &buf, maxRead, best.format == TXT && opts.TranscodeTXTToUTF8)
		if err != nil {
			return 0, nil, err
		}
		payload := buf.Bytes()
		if err := ValidateBookBytes(payload, best.format); err != nil {
			return 0, nil, err
		}
		return n, payload, nil
	}

	ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(archiveExt)), ".")
	switch ext {
	case "zip":
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return ExtractResult{}, nil, apperr.Unsupported("corrupted or invalid ZIP archive")
		}
		return extractZIPWithSink(zr, opts, memSink)
	case "rar":
		openRAR := func() (*rardecode.Reader, func() error, error) {
			rr, err := rardecode.NewReader(bytes.NewReader(data))
			if err != nil {
				return nil, nil, err
			}
			return rr, func() error { return nil }, nil
		}
		return extractRARWithSink(openRAR, opts, memSink)
	case "7z":
		zr, err := sevenzip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return ExtractResult{}, nil, mapSevenZipError(err)
		}
		return extractSevenZipWithSink(zr, int64(len(data)), opts, memSink)
	default:
		return ExtractResult{}, nil, apperr.Unsupported("unsupported archive format: " + ext)
	}
}

type archiveWriteFunc func(r io.Reader, best archiveCandidate, maxRead int64) (int64, []byte, error)

func extractZIPWithSink(zr *zip.Reader, opts ExtractOptions, writeFn archiveWriteFunc) (ExtractResult, []byte, error) {
	if len(zr.File) > opts.MaxEntries {
		return ExtractResult{}, nil, errArchiveBomb(fmt.Sprintf("archive exceeds %d entries", opts.MaxEntries))
	}
	var (
		totalUncompressed uint64
		candidates        []archiveCandidate
	)
	for idx, f := range zr.File {
		if err := validateArchivePath(f.Name); err != nil {
			return ExtractResult{}, nil, err
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return ExtractResult{}, nil, errArchiveBomb("archive contains symlink entry")
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Flags&0x1 != 0 {
			return ExtractResult{}, nil, errArchiveEncrypted("ZIP archive contains encrypted entries")
		}
		if f.UncompressedSize64 > uint64(opts.MaxBytes) {
			return ExtractResult{}, nil, errArchiveBomb("archive entry exceeds max allowed size")
		}
		totalUncompressed += f.UncompressedSize64
		if totalUncompressed > uint64(opts.MaxBytes)*4 {
			return ExtractResult{}, nil, errArchiveBomb("archive total declared size exceeds safety limit")
		}
		if f.CompressedSize64 > 0 && int64(f.UncompressedSize64/f.CompressedSize64) > opts.MaxRatio {
			return ExtractResult{}, nil, errArchiveBomb("archive entry compression ratio exceeds safety limit")
		}
		if c, ok := scoreBookCandidate(idx, f.Name, int64(f.UncompressedSize64)); ok {
			candidates = append(candidates, c)
		}
	}

	best, ok := pickBestCandidate(candidates)
	if !ok {
		return ExtractResult{}, nil, errArchiveNoBook("archive contains no supported ebook file")
	}

	f := zr.File[best.index]
	rc, err := f.Open()
	if err != nil {
		return ExtractResult{}, nil, errArchiveEncrypted("failed to open ZIP entry")
	}
	defer rc.Close()

	maxRead := boundedEntryMaxRead(opts.MaxBytes, int64(f.CompressedSize64), opts.MaxRatio)
	size, payload, err := writeFn(rc, best, maxRead)
	if err != nil {
		return ExtractResult{}, nil, err
	}
	return ExtractResult{
		OriginalEntryName: path.Base(strings.ReplaceAll(best.name, "\\", "/")),
		Format:            best.format,
		SizeBytes:         size,
	}, payload, nil
}

func extractSevenZipWithSink(zr *sevenzip.Reader, archiveSize int64, opts ExtractOptions, writeFn archiveWriteFunc) (ExtractResult, []byte, error) {
	if len(zr.File) > opts.MaxEntries {
		return ExtractResult{}, nil, errArchiveBomb(fmt.Sprintf("7z archive exceeds %d entries", opts.MaxEntries))
	}
	var (
		totalUncompressed uint64
		candidates        []archiveCandidate
	)
	for idx, f := range zr.File {
		if err := validateArchivePath(f.Name); err != nil {
			return ExtractResult{}, nil, err
		}
		fi := f.FileInfo()
		if fi.Mode()&os.ModeSymlink != 0 {
			return ExtractResult{}, nil, errArchiveBomb("7z archive contains symlink entry")
		}
		if fi.IsDir() {
			continue
		}
		sz := f.UncompressedSize
		if sz > uint64(opts.MaxBytes) {
			return ExtractResult{}, nil, errArchiveBomb("7z archive entry exceeds max allowed size")
		}
		totalUncompressed += sz
		if totalUncompressed > uint64(opts.MaxBytes)*4 {
			return ExtractResult{}, nil, errArchiveBomb("7z archive total declared size exceeds safety limit")
		}
		if archiveSize > 0 && opts.MaxRatio > 0 && int64(sz/uint64(archiveSize)) > opts.MaxRatio {
			return ExtractResult{}, nil, errArchiveBomb("7z archive entry compression ratio exceeds safety limit")
		}
		if c, ok := scoreBookCandidate(idx, f.Name, int64(sz)); ok {
			candidates = append(candidates, c)
		}
	}
	if archiveSize > 0 && opts.MaxRatio > 0 && int64(totalUncompressed/uint64(archiveSize)) > opts.MaxRatio {
		return ExtractResult{}, nil, errArchiveBomb("7z archive total compression ratio exceeds safety limit")
	}

	best, ok := pickBestCandidate(candidates)
	if !ok {
		return ExtractResult{}, nil, errArchiveNoBook("7z archive contains no supported ebook file")
	}

	f := zr.File[best.index]
	rc, err := f.Open()
	if err != nil {
		return ExtractResult{}, nil, mapSevenZipError(err)
	}
	defer rc.Close()

	maxRead := boundedEntryMaxRead(opts.MaxBytes, archiveSize, opts.MaxRatio)
	size, payload, err := writeFn(rc, best, maxRead)
	if err != nil {
		return ExtractResult{}, nil, err
	}
	return ExtractResult{
		OriginalEntryName: path.Base(strings.ReplaceAll(best.name, "\\", "/")),
		Format:            best.format,
		SizeBytes:         size,
	}, payload, nil
}

func mapSevenZipError(err error) error {
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "encrypt") || strings.Contains(msg, "password") || strings.Contains(msg, "aes") {
		return errArchiveEncrypted("7z archive is password-protected")
	}
	return apperr.Unsupported("invalid or corrupted 7z archive")
}

func extractRARWithSink(openRAR func() (*rardecode.Reader, func() error, error), opts ExtractOptions, writeFn archiveWriteFunc) (ExtractResult, []byte, error) {
	rrScan, closeScan, err := openRAR()
	if err != nil {
		return ExtractResult{}, nil, mapRARError(err)
	}
	candidates, scanErr := scanRARCandidatesReader(rrScan, opts)
	_ = closeScan()
	if scanErr != nil {
		return ExtractResult{}, nil, scanErr
	}
	best, ok := pickBestCandidate(candidates)
	if !ok {
		return ExtractResult{}, nil, errArchiveNoBook("RAR archive contains no supported ebook file")
	}

	rr, closeExtract, err := openRAR()
	if err != nil {
		return ExtractResult{}, nil, mapRARError(err)
	}
	defer closeExtract()

	for idx := 0; ; idx++ {
		hdr, err := rr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ExtractResult{}, nil, mapRARError(err)
		}
		if idx != best.index {
			continue
		}
		maxRead := boundedEntryMaxRead(opts.MaxBytes, hdr.PackedSize, opts.MaxRatio)
		size, payload, err := writeFn(rr, best, maxRead)
		if err != nil {
			return ExtractResult{}, nil, err
		}
		return ExtractResult{
			OriginalEntryName: path.Base(strings.ReplaceAll(best.name, "\\", "/")),
			Format:            best.format,
			SizeBytes:         size,
		}, payload, nil
	}
	return ExtractResult{}, nil, errArchiveNoBook("selected RAR entry missing on second pass")
}

func boundedEntryMaxRead(maxBytes, packedSize, maxRatio int64) int64 {
	maxRead := maxBytes
	if packedSize > 0 {
		ratioCap := packedSize * maxRatio
		if ratioCap > 0 && ratioCap < maxRead {
			maxRead = ratioCap
		}
	}
	return maxRead
}

func scanRARCandidatesReader(rr *rardecode.Reader, opts ExtractOptions) ([]archiveCandidate, error) {
	var (
		candidates        []archiveCandidate
		totalUncompressed int64
	)
	for idx := 0; ; idx++ {
		hdr, err := rr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, mapRARError(err)
		}
		if idx+1 > opts.MaxEntries {
			return nil, errArchiveBomb(fmt.Sprintf("archive exceeds %d entries", opts.MaxEntries))
		}
		if err := validateArchivePath(hdr.Name); err != nil {
			return nil, err
		}
		if hdr.Mode()&os.ModeSymlink != 0 {
			return nil, errArchiveBomb("archive contains symlink entry")
		}
		if hdr.IsDir {
			continue
		}
		if hdr.UnPackedSize > opts.MaxBytes {
			return nil, errArchiveBomb("archive entry exceeds max allowed size")
		}
		totalUncompressed += hdr.UnPackedSize
		if totalUncompressed > opts.MaxBytes*4 {
			return nil, errArchiveBomb("archive total declared size exceeds safety limit")
		}
		if hdr.PackedSize > 0 && hdr.UnPackedSize/hdr.PackedSize > opts.MaxRatio {
			return nil, errArchiveBomb("archive entry compression ratio exceeds safety limit")
		}
		if c, ok := scoreBookCandidate(idx, hdr.Name, hdr.UnPackedSize); ok {
			candidates = append(candidates, c)
		}
	}
	return candidates, nil
}

func mapRARError(err error) error {
	msg := strings.ToLower(err.Error())
	if errors.Is(err, rardecode.ErrArchiveEncrypted) || strings.Contains(msg, "encrypt") || strings.Contains(msg, "password") {
		return errArchiveEncrypted("RAR archive is password-protected")
	}
	return apperr.Unsupported("invalid or corrupted RAR archive")
}

func validateArchivePath(raw string) error {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return errArchiveBomb("invalid empty or NUL archive entry name")
	}
	norm := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(norm, "/") || (len(norm) >= 2 && norm[1] == ':') {
		return errArchiveBomb("archive contains absolute path")
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return errArchiveBomb("archive contains path traversal segment")
		}
	}
	return nil
}

func scoreBookCandidate(idx int, rawName string, size int64) (archiveCandidate, bool) {
	norm := strings.ReplaceAll(rawName, "\\", "/")
	lower := strings.ToLower(norm)
	if strings.HasPrefix(lower, "__macosx/") || strings.Contains(lower, "/__macosx/") {
		return archiveCandidate{}, false
	}
	base := path.Base(lower)
	if base == ".ds_store" || base == "thumbs.db" {
		return archiveCandidate{}, false
	}
	format, ok := FormatOf(base)
	if !ok {
		return archiveCandidate{}, false
	}
	if format == TXT && isLikelyAdTXT(base, size) {
		return archiveCandidate{}, false
	}
	return archiveCandidate{
		index:  idx,
		name:   rawName,
		format: format,
		size:   size,
		score:  formatPriorityScore(format),
	}, true
}

func isLikelyAdTXT(baseLower string, size int64) bool {
	if size >= 16*1024 {
		return false
	}
	for _, kw := range []string{"readme", "说明", "声明", "网址", "广告", "必看", "论坛", "宣传", "推广"} {
		if strings.Contains(baseLower, kw) {
			return true
		}
	}
	return false
}

func pickBestCandidate(candidates []archiveCandidate) (archiveCandidate, bool) {
	if len(candidates) == 0 {
		return archiveCandidate{}, false
	}
	best := candidates[0]
	for _, c := range candidates[1:] {
		if c.score > best.score || (c.score == best.score && c.size > best.size) {
			best = c
		}
	}
	return best, true
}

func copyBoundedToFile(r io.Reader, destPath string, maxBytes int64, transcodeTXT bool) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	n, err := copyBoundedToWriter(r, out, maxBytes, transcodeTXT)
	if err != nil {
		return 0, err
	}
	if err := out.Sync(); err != nil {
		return 0, err
	}
	return n, nil
}

func copyBoundedToWriter(r io.Reader, out io.Writer, maxBytes int64, transcodeTXT bool) (int64, error) {
	if transcodeTXT {
		return StreamDecodeTextToUTF8(r, out, maxBytes)
	}
	limited := io.LimitReader(r, maxBytes+1)
	n, err := io.Copy(out, limited)
	if err != nil {
		return 0, err
	}
	if n > maxBytes {
		return 0, errArchiveBomb("extracted entry exceeded safety limit")
	}
	return n, nil
}
