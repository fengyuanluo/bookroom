package packager

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/bodgit/sevenzip"
	"github.com/nwaples/rardecode/v2"

	"bookroom/internal/apperr"
)

const (
	MaxArchiveBytes     int64 = 512 << 20 // 512 MiB max extracted book
	MaxArchiveEntries   int   = 4096
	MaxCompressionRatio int64 = 100
)

var errRARBudgetExceeded = errors.New("rar decompression budget exceeded")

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
	return ExtractSingleBookContext(context.Background(), archivePath, archiveExt, destPath, opts)
}

// ExtractSingleBookContext is ExtractSingleBook with cancellation and deadline support.
func ExtractSingleBookContext(ctx context.Context, archivePath, archiveExt, destPath string, opts ExtractOptions) (ExtractResult, error) {
	if err := ctx.Err(); err != nil {
		return ExtractResult{}, err
	}
	opts = normalizeExtractOptions(opts)

	ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(archiveExt)), ".")
	if ext == "" {
		ext = strings.TrimPrefix(strings.ToLower(filepath.Ext(archivePath)), ".")
	}
	fileSink := func(r io.Reader, best archiveCandidate, maxRead int64) (int64, []byte, error) {
		n, copyErr := copyBoundedToFile(ctx, r, destPath, maxRead, best.format == TXT && opts.TranscodeTXTToUTF8)
		if copyErr != nil {
			_ = os.Remove(destPath)
			return 0, nil, copyErr
		}
		if valErr := ValidateBookFileContext(ctx, destPath, best.format); valErr != nil {
			_ = os.Remove(destPath)
			return 0, nil, valErr
		}
		return n, nil, nil
	}

	switch ext {
	case "zip":
		zf, err := os.Open(archivePath)
		if err != nil {
			return ExtractResult{}, apperr.Unsupported("corrupted or invalid ZIP archive")
		}
		defer zf.Close()
		fi, err := zf.Stat()
		if err != nil {
			return ExtractResult{}, apperr.Unsupported("corrupted or invalid ZIP archive")
		}
		rawCounter := &countingReaderAt{r: zf}
		zr, err := zip.NewReader(rawCounter, fi.Size())
		if err != nil {
			return ExtractResult{}, apperr.Unsupported("corrupted or invalid ZIP archive")
		}
		res, _, err := extractZIPWithSink(ctx, zr, fi.Size(), rawCounter, opts, fileSink)
		return res, err
	case "rar":
		openRAR := func() (*rardecode.Reader, func() error, error) {
			rc, err := rardecode.OpenReader(archivePath, rardecode.MaxDictionarySize(MaxRARDictionaryBytes))
			if err != nil {
				return nil, nil, err
			}
			return &rc.Reader, rc.Close, nil
		}
		res, _, err := extractRARWithSink(ctx, openRAR, opts, fileSink)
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
		res, _, err := extractSevenZipWithSink(ctx, &zr.Reader, fi.Size(), opts, fileSink)
		return res, err
	default:
		return ExtractResult{}, apperr.Unsupported("unsupported archive format: " + ext)
	}
}

// ExtractSingleBookBytes extracts the highest-priority single book from an in-memory ZIP, RAR, or 7z archive.
func ExtractSingleBookBytes(data []byte, archiveExt string, opts ExtractOptions) (ExtractResult, []byte, error) {
	return ExtractSingleBookBytesContext(context.Background(), data, archiveExt, opts)
}

// ExtractSingleBookBytesContext is ExtractSingleBookBytes with cancellation support.
func ExtractSingleBookBytesContext(ctx context.Context, data []byte, archiveExt string, opts ExtractOptions) (ExtractResult, []byte, error) {
	if err := ctx.Err(); err != nil {
		return ExtractResult{}, nil, err
	}
	opts = normalizeExtractOptions(opts)
	memSink := func(r io.Reader, best archiveCandidate, maxRead int64) (int64, []byte, error) {
		var buf bytes.Buffer
		n, err := copyBoundedToWriter(ctx, r, &buf, maxRead, best.format == TXT && opts.TranscodeTXTToUTF8)
		if err != nil {
			return 0, nil, err
		}
		if err := ctx.Err(); err != nil {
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
		rawCounter := &countingReaderAt{r: bytes.NewReader(data)}
		zr, err := zip.NewReader(rawCounter, int64(len(data)))
		if err != nil {
			return ExtractResult{}, nil, apperr.Unsupported("corrupted or invalid ZIP archive")
		}
		return extractZIPWithSink(ctx, zr, int64(len(data)), rawCounter, opts, memSink)
	case "rar":
		openRAR := func() (*rardecode.Reader, func() error, error) {
			rr, err := rardecode.NewReader(bytes.NewReader(data), rardecode.MaxDictionarySize(MaxRARDictionaryBytes))
			if err != nil {
				return nil, nil, err
			}
			return rr, func() error { return nil }, nil
		}
		return extractRARWithSink(ctx, openRAR, opts, memSink)
	case "7z":
		zr, err := sevenzip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return ExtractResult{}, nil, mapSevenZipError(err)
		}
		return extractSevenZipWithSink(ctx, zr, int64(len(data)), opts, memSink)
	default:
		return ExtractResult{}, nil, apperr.Unsupported("unsupported archive format: " + ext)
	}
}

type archiveWriteFunc func(r io.Reader, best archiveCandidate, maxRead int64) (int64, []byte, error)

type countingReaderAt struct {
	r    io.ReaderAt
	read atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	if n > 0 {
		c.read.Add(int64(n))
	}
	return n, err
}

func (c *countingReaderAt) Reset() { c.read.Store(0) }

func (c *countingReaderAt) BytesRead() int64 { return c.read.Load() }

// zipRatioReader enforces opts.MaxRatio against actual compressed bytes read from the raw
// archive stream (preventing forged ZIP header CompressedSize64 values from bypassing ratio checks).
type zipRatioReader struct {
	r          io.Reader
	rawCounter *countingReaderAt
	maxRatio   int64
	uncomp     int64
}

func (z *zipRatioReader) checkRatio() error {
	if z.maxRatio <= 0 || z.uncomp <= zipRatioFloorBytes {
		return nil
	}
	comp := z.rawCounter.BytesRead()
	if comp <= 0 || z.uncomp/comp > z.maxRatio {
		return errArchiveBomb("archive entry actual compression ratio exceeds safety limit")
	}
	return nil
}

func (z *zipRatioReader) Read(p []byte) (int, error) {
	n, err := z.r.Read(p)
	if n > 0 {
		z.uncomp += int64(n)
		if rerr := z.checkRatio(); rerr != nil {
			return 0, rerr
		}
	}
	if err == io.EOF {
		if rerr := z.checkRatio(); rerr != nil {
			return 0, rerr
		}
	}
	return n, err
}

func extractZIPWithSink(ctx context.Context, zr *zip.Reader, archiveSize int64, rawCounter *countingReaderAt, opts ExtractOptions, writeFn archiveWriteFunc) (ExtractResult, []byte, error) {
	if err := ctx.Err(); err != nil {
		return ExtractResult{}, nil, err
	}
	if len(zr.File) > opts.MaxEntries {
		return ExtractResult{}, nil, errArchiveBomb(fmt.Sprintf("archive exceeds %d entries", opts.MaxEntries))
	}
	var (
		totalUncompressed uint64
		candidates        []archiveCandidate
		seenNames         = make(map[string]struct{}, len(zr.File))
	)
	for idx, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return ExtractResult{}, nil, err
		}
		if err := validateArchivePath(f.Name); err != nil {
			return ExtractResult{}, nil, err
		}
		normName := strings.ReplaceAll(f.Name, "\\", "/")
		if _, dup := seenNames[normName]; dup {
			return ExtractResult{}, nil, errArchiveBomb("archive contains duplicate entry names")
		}
		seenNames[normName] = struct{}{}
		if f.Mode()&os.ModeSymlink != 0 {
			return ExtractResult{}, nil, errArchiveBomb("archive contains symlink entry")
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Flags&0x1 != 0 {
			return ExtractResult{}, nil, errArchiveEncrypted("ZIP archive contains encrypted entries")
		}
		if archiveSize > 0 && f.CompressedSize64 > uint64(archiveSize) {
			return ExtractResult{}, nil, errArchiveBomb("archive entry compressed size exceeds archive size")
		}
		if f.UncompressedSize64 > uint64(opts.MaxBytes) {
			return ExtractResult{}, nil, errArchiveBomb("archive entry exceeds max allowed size")
		}
		if f.UncompressedSize64 > uint64(opts.MaxBytes)*4-totalUncompressed {
			return ExtractResult{}, nil, errArchiveBomb("archive total declared size exceeds safety limit")
		}
		totalUncompressed += f.UncompressedSize64
		effComp := f.CompressedSize64
		if archiveSize > 0 && effComp > uint64(archiveSize) {
			effComp = uint64(archiveSize)
		}
		if f.UncompressedSize64 > uint64(zipRatioFloorBytes) && (effComp == 0 || int64(f.UncompressedSize64/effComp) > opts.MaxRatio) {
			return ExtractResult{}, nil, errArchiveBomb("archive entry compression ratio exceeds safety limit")
		}
		if c, ok := scoreBookCandidate(idx, f.Name, int64(f.UncompressedSize64)); ok {
			candidates = append(candidates, c)
		}
	}
	if archiveSize > 0 && opts.MaxRatio > 0 && totalUncompressed > uint64(zipRatioFloorBytes) && int64(totalUncompressed/uint64(archiveSize)) > opts.MaxRatio {
		return ExtractResult{}, nil, errArchiveBomb("archive total compression ratio exceeds safety limit")
	}

	best, ok := pickBestCandidate(candidates)
	if !ok {
		return ExtractResult{}, nil, errArchiveNoBook("archive contains no supported ebook file")
	}

	f := zr.File[best.index]
	if rawCounter != nil {
		rawCounter.Reset()
	}
	rc, err := f.Open()
	if err != nil {
		return ExtractResult{}, nil, errArchiveEncrypted("failed to open ZIP entry")
	}
	defer rc.Close()

	effPacked := int64(f.CompressedSize64)
	if archiveSize > 0 && (effPacked <= 0 || effPacked > archiveSize) {
		effPacked = archiveSize
	}
	maxRead := boundedEntryMaxRead(opts.MaxBytes, effPacked, opts.MaxRatio)
	var src io.Reader = rc
	if rawCounter != nil {
		src = &zipRatioReader{r: rc, rawCounter: rawCounter, maxRatio: opts.MaxRatio}
	}
	size, payload, err := writeFn(src, best, maxRead)
	if err != nil {
		return ExtractResult{}, nil, err
	}
	return ExtractResult{
		OriginalEntryName: path.Base(strings.ReplaceAll(best.name, "\\", "/")),
		Format:            best.format,
		SizeBytes:         size,
	}, payload, nil
}

func extractSevenZipWithSink(ctx context.Context, zr *sevenzip.Reader, archiveSize int64, opts ExtractOptions, writeFn archiveWriteFunc) (ExtractResult, []byte, error) {
	if err := ctx.Err(); err != nil {
		return ExtractResult{}, nil, err
	}
	if len(zr.File) > opts.MaxEntries {
		return ExtractResult{}, nil, errArchiveBomb(fmt.Sprintf("7z archive exceeds %d entries", opts.MaxEntries))
	}
	var (
		totalUncompressed uint64
		candidates        []archiveCandidate
		seenNames         = make(map[string]struct{}, len(zr.File))
	)
	for idx, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return ExtractResult{}, nil, err
		}
		if err := validateArchivePath(f.Name); err != nil {
			return ExtractResult{}, nil, err
		}
		normName := strings.ReplaceAll(f.Name, "\\", "/")
		if _, dup := seenNames[normName]; dup {
			return ExtractResult{}, nil, errArchiveBomb("7z archive contains duplicate entry names")
		}
		seenNames[normName] = struct{}{}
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
		if sz > uint64(opts.MaxBytes)*4-totalUncompressed {
			return ExtractResult{}, nil, errArchiveBomb("7z archive total declared size exceeds safety limit")
		}
		totalUncompressed += sz
		if archiveSize > 0 && opts.MaxRatio > 0 && sz > uint64(zipRatioFloorBytes) && int64(sz/uint64(archiveSize)) > opts.MaxRatio {
			return ExtractResult{}, nil, errArchiveBomb("7z archive entry compression ratio exceeds safety limit")
		}
		if c, ok := scoreBookCandidate(idx, f.Name, int64(sz)); ok {
			candidates = append(candidates, c)
		}
	}
	if archiveSize > 0 && opts.MaxRatio > 0 && totalUncompressed > uint64(zipRatioFloorBytes) && int64(totalUncompressed/uint64(archiveSize)) > opts.MaxRatio {
		return ExtractResult{}, nil, errArchiveBomb("7z archive total compression ratio exceeds safety limit")
	}

	best, ok := pickBestCandidate(candidates)
	if !ok {
		return ExtractResult{}, nil, errArchiveNoBook("7z archive contains no supported ebook file")
	}

	maxRead := boundedEntryMaxRead(opts.MaxBytes, archiveSize, opts.MaxRatio)
	// sevenzip.File.Open() internally skips all preceding entries in a solid folder via
	// io.CopyN(io.Discard, ...) without checking ctx; bound the skipped bytes BEFORE Open().
	var precedingBytes uint64
	for i := 0; i < best.index; i++ {
		if zr.File[i].FileInfo().IsDir() {
			continue
		}
		if zr.File[i].UncompressedSize > uint64(maxRead)-precedingBytes {
			return ExtractResult{}, nil, errArchiveBomb("7z solid archive skipped bytes exceed safety limit")
		}
		precedingBytes += zr.File[i].UncompressedSize
	}
	f := zr.File[best.index]
	if f.UncompressedSize > uint64(maxRead)-precedingBytes && precedingBytes > uint64(zipRatioFloorBytes) {
		return ExtractResult{}, nil, errArchiveBomb("7z solid archive total decompression exceeds safety limit")
	}
	rc, err := f.Open()
	if err != nil {
		if ctx.Err() != nil {
			return ExtractResult{}, nil, ctx.Err()
		}
		return ExtractResult{}, nil, mapSevenZipError(err)
	}
	defer rc.Close()

	budget := maxRead
	bounded := &budgetContextReader{ctx: ctx, r: rc, remaining: &budget}
	size, payload, err := writeFn(bounded, best, maxRead)
	if err != nil {
		return ExtractResult{}, nil, err
	}
	if err := ctx.Err(); err != nil {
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

func extractRARWithSink(ctx context.Context, openRAR func() (*rardecode.Reader, func() error, error), opts ExtractOptions, writeFn archiveWriteFunc) (ExtractResult, []byte, error) {
	if err := ctx.Err(); err != nil {
		return ExtractResult{}, nil, err
	}
	rrScan, closeScan, err := openRAR()
	if err != nil {
		return ExtractResult{}, nil, mapRARError(err)
	}
	candidates, scanErr := scanRARCandidatesReader(ctx, rrScan, opts)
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

	budget := MaxRARDecompressedBytes
	var firstEntryUnread int64
	for idx := 0; ; idx++ {
		if err := ctx.Err(); err != nil {
			return ExtractResult{}, nil, err
		}
		hdr, err := rr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return ExtractResult{}, nil, ctx.Err()
			}
			return ExtractResult{}, nil, mapRARError(err)
		}
		if !hdr.IsDir && (hdr.UnPackedSize < 0 || hdr.PackedSize < 0) {
			return ExtractResult{}, nil, errArchiveBomb("RAR archive entry has negative declared size")
		}
		if idx == 1 && hdr.Solid && firstEntryUnread > 0 {
			budget -= firstEntryUnread
			firstEntryUnread = 0
			if budget < 0 {
				return ExtractResult{}, nil, errArchiveBomb("RAR decompression budget exceeded")
			}
		}
		if idx == best.index {
			maxRead := boundedEntryMaxRead(opts.MaxBytes, hdr.PackedSize, opts.MaxRatio)
			br := &rarBudgetReader{r: rr, remaining: &budget, ctx: ctx}
			size, payload, err := writeFn(br, best, maxRead)
			if err != nil {
				if errors.Is(err, errRARBudgetExceeded) {
					return ExtractResult{}, nil, errArchiveBomb("RAR decompression budget exceeded")
				}
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
					return ExtractResult{}, nil, ctx.Err()
				}
				return ExtractResult{}, nil, err
			}
			return ExtractResult{
				OriginalEntryName: path.Base(strings.ReplaceAll(best.name, "\\", "/")),
				Format:            best.format,
				SizeBytes:         size,
			}, payload, nil
		}
		if hdr.IsDir {
			continue
		}
		if hdr.Solid {
			br := &rarBudgetReader{r: rr, remaining: &budget, ctx: ctx}
			if _, derr := io.Copy(io.Discard, br); derr != nil {
				if errors.Is(derr, errRARBudgetExceeded) {
					return ExtractResult{}, nil, errArchiveBomb("RAR decompression budget exceeded")
				}
				if ctx.Err() != nil {
					return ExtractResult{}, nil, ctx.Err()
				}
				return ExtractResult{}, nil, mapRARError(derr)
			}
		} else if idx == 0 {
			firstEntryUnread = hdr.UnPackedSize
		}
	}
	return ExtractResult{}, nil, errArchiveNoBook("selected RAR entry missing on second pass")
}

func boundedEntryMaxRead(maxBytes, packedSize, maxRatio int64) int64 {
	maxRead := maxBytes
	if packedSize > 0 && maxRatio > 0 && packedSize <= maxBytes/maxRatio {
		ratioCap := packedSize * maxRatio
		// Small highly-compressible entries get the same floor as validation.
		if ratioCap < zipRatioFloorBytes {
			ratioCap = zipRatioFloorBytes
		}
		if ratioCap < maxRead {
			maxRead = ratioCap
		}
	}
	return maxRead
}

func scanRARCandidatesReader(ctx context.Context, rr *rardecode.Reader, opts ExtractOptions) ([]archiveCandidate, error) {
	var (
		candidates        []archiveCandidate
		totalUncompressed int64
		budget            = MaxRARDecompressedBytes
		firstEntryUnread  int64
	)
	for idx := 0; ; idx++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hdr, err := rr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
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
		if idx == 1 && hdr.Solid && firstEntryUnread > 0 {
			budget -= firstEntryUnread
			firstEntryUnread = 0
			if budget < 0 {
				return nil, errArchiveBomb("RAR decompression budget exceeded")
			}
		}
		if !hdr.IsDir {
			if hdr.UnPackedSize < 0 || hdr.PackedSize < 0 {
				return nil, errArchiveBomb("RAR archive entry has negative declared size")
			}
			if hdr.UnPackedSize > opts.MaxBytes {
				return nil, errArchiveBomb("archive entry exceeds max allowed size")
			}
			if hdr.UnPackedSize > opts.MaxBytes*4-totalUncompressed {
				return nil, errArchiveBomb("archive total declared size exceeds safety limit")
			}
			totalUncompressed += hdr.UnPackedSize
			if hdr.UnPackedSize > zipRatioFloorBytes && (hdr.PackedSize == 0 || hdr.UnPackedSize/hdr.PackedSize > opts.MaxRatio) {
				return nil, errArchiveBomb("archive entry compression ratio exceeds safety limit")
			}
			if hdr.Solid {
				br := &rarBudgetReader{r: rr, remaining: &budget, ctx: ctx}
				if _, derr := io.Copy(io.Discard, br); derr != nil {
					if errors.Is(derr, errRARBudgetExceeded) {
						return nil, errArchiveBomb("RAR decompression budget exceeded")
					}
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					return nil, mapRARError(derr)
				}
			} else if idx == 0 {
				firstEntryUnread = hdr.UnPackedSize
			}
			if c, ok := scoreBookCandidate(idx, hdr.Name, hdr.UnPackedSize); ok {
				candidates = append(candidates, c)
			}
		}
	}
	return candidates, nil
}

type rarBudgetReader struct {
	r         io.Reader
	remaining *int64
	read      int64
	ctx       context.Context
}

func (b *rarBudgetReader) Read(p []byte) (int, error) {
	if b.ctx != nil {
		if err := b.ctx.Err(); err != nil {
			return 0, err
		}
	}
	if *b.remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			return 0, errRARBudgetExceeded
		}
		return 0, err
	}
	if int64(len(p)) > *b.remaining {
		p = p[:*b.remaining]
	}
	n, err := b.r.Read(p)
	*b.remaining -= int64(n)
	b.read += int64(n)
	return n, err
}

type budgetContextReader struct {
	ctx       context.Context
	r         io.Reader
	remaining *int64
}

func (b *budgetContextReader) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if *b.remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			return 0, errArchiveBomb("extracted entry exceeded safety limit")
		}
		return 0, err
	}
	if int64(len(p)) > *b.remaining {
		p = p[:*b.remaining]
	}
	n, err := b.r.Read(p)
	*b.remaining -= int64(n)
	return n, err
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	if err != nil {
		return n, err
	}
	if cerr := c.ctx.Err(); cerr != nil {
		return n, cerr
	}
	return n, nil
}

func mapRARError(err error) error {
	msg := strings.ToLower(err.Error())
	if errors.Is(err, rardecode.ErrArchiveEncrypted) || strings.Contains(msg, "encrypt") || strings.Contains(msg, "password") {
		return errArchiveEncrypted("RAR archive is password-protected")
	}
	return apperr.Unsupported("invalid or corrupted RAR archive")
}

func ValidateArchiveEntryPath(raw string) error {
	return validateArchivePath(raw)
}

func validateArchivePath(raw string) error {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return errArchiveBomb("invalid empty or NUL archive entry name")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return errArchiveBomb("archive contains control character in entry name")
		}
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

func copyBoundedToFile(ctx context.Context, r io.Reader, destPath string, maxBytes int64, transcodeTXT bool) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	n, err := copyBoundedToWriter(ctx, r, out, maxBytes, transcodeTXT)
	if err != nil {
		return 0, err
	}
	if err := out.Sync(); err != nil {
		return 0, err
	}
	return n, nil
}

func copyBoundedToWriter(ctx context.Context, r io.Reader, out io.Writer, maxBytes int64, transcodeTXT bool) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	reader := io.Reader(&contextReader{ctx: ctx, r: r})
	if transcodeTXT {
		return StreamDecodeTextToUTF8(reader, out, maxBytes)
	}
	limited := io.LimitReader(reader, maxBytes+1)
	n, err := io.Copy(out, limited)
	if err != nil {
		return 0, err
	}
	if n > maxBytes {
		return 0, errArchiveBomb("extracted entry exceeded safety limit")
	}
	return n, nil
}
