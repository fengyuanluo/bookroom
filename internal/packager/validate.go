package packager

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"bookroom/internal/apperr"
	sdkhash "bookroom/internal/hash"
	"bookroom/internal/model"
)

// BookFormat is a BookRoom-aligned book format identifier.
type BookFormat string

const (
	EPUB BookFormat = "EPUB"
	PDF  BookFormat = "PDF"
	MOBI BookFormat = "MOBI"
	AZW  BookFormat = "AZW"
	AZW3 BookFormat = "AZW3"
	CBZ  BookFormat = "CBZ"
	CBR  BookFormat = "CBR"
	FB2  BookFormat = "FB2"
	FBZ  BookFormat = "FBZ"
	TXT  BookFormat = "TXT"
	MD   BookFormat = "MD"
)

const (
	MaxZipValidateEntries         = 100000
	MaxRAREntries                 = 100000
	MaxRARDecompressedBytes int64 = 128 << 20
	MaxRARDictionaryBytes   int64 = 64 << 20
	MaxCoverBytes                 = 10 << 20
)

var formatByExt = map[string]BookFormat{
	"epub": EPUB,
	"pdf":  PDF,
	"mobi": MOBI,
	"azw":  AZW,
	"azw3": AZW3,
	"cbz":  CBZ,
	"cbr":  CBR,
	"fb2":  FB2,
	"fbz":  FBZ,
	"txt":  TXT,
	"md":   MD,
}

// FormatOf derives the BookFormat from a filename or extension.
func FormatOf(name string) (BookFormat, bool) {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	if ext == "" {
		ext = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), ".")
	}
	f, ok := formatByExt[ext]
	return f, ok
}

// Ext returns the lowercase file extension without a leading dot.
func (f BookFormat) Ext() string { return strings.ToLower(string(f)) }

// ValidateBookFile verifies file magic bytes, non-empty content, and archive integrity.
func ValidateBookFile(path string, format BookFormat) error {
	return ValidateBookFileContext(context.Background(), path, format)
}

// ValidateBookFileContext is ValidateBookFile with cancellation support.
func ValidateBookFileContext(ctx context.Context, path string, format BookFormat) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	return ValidateBookReaderAtContext(ctx, f, st.Size(), format)
}

// ValidateBookBytes verifies an in-memory book payload's magic bytes, non-empty content, and archive integrity.
func ValidateBookBytes(data []byte, format BookFormat) error {
	return ValidateBookReaderAt(bytes.NewReader(data), int64(len(data)), format)
}

// ValidateBookReaderAt verifies book magic bytes, non-empty content, and archive integrity from r.
func ValidateBookReaderAt(r io.ReaderAt, size int64, format BookFormat) error {
	return ValidateBookReaderAtContext(context.Background(), r, size, format)
}

// ValidateBookReaderAtContext is ValidateBookReaderAt with cancellation support and strict archive
// path-traversal validation for ZIP-backed formats (EPUB/CBZ/FBZ).
func ValidateBookReaderAtContext(ctx context.Context, r io.ReaderAt, size int64, format BookFormat) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if size <= 0 {
		return apperr.Unsupported("book file is empty")
	}
	var buf [4096]byte
	n, err := io.ReadFull(io.NewSectionReader(r, 0, size), buf[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}
	head := buf[:n]

	if LooksLikeHTML(head) {
		return apperr.Unsupported("file appears to be HTML/challenge page, not a valid " + string(format))
	}

	switch format {
	case TXT, MD:
		if kind := detectBinaryMagic(head); kind != "" {
			return apperr.Unsupported("text file contains binary " + kind + " payload")
		}
		utf16BOM := hasUTF16BOM(head)
		if !utf16BOM && bytes.IndexByte(head, 0) >= 0 {
			return apperr.Unsupported("text file contains binary NUL bytes")
		}
		if utf16BOM {
			if len(head) < 4 {
				return apperr.Unsupported("text file contains only BOM")
			}
			return nil
		}
		if hasNonWhitespace(head) {
			return nil
		}
		return scanForNonWhitespace(io.NewSectionReader(r, int64(n), max(0, size-int64(n))))
	case EPUB:
		zr, err := zip.NewReader(r, size)
		if err != nil {
			return apperr.Unsupported("invalid EPUB archive")
		}
		if len(zr.File) > MaxZipValidateEntries {
			return apperr.Unsupported("EPUB archive has too many entries")
		}
		hasContainer := false
		for _, entry := range zr.File {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.Flags&0x1 != 0 {
				return apperr.New(422, "archive_encrypted", "EPUB archive contains encrypted entries")
			}
			if err := validateArchivePath(entry.Name); err != nil {
				return apperr.Unsupported("invalid EPUB archive entry path")
			}
			if entry.Name == "META-INF/container.xml" && !entry.FileInfo().IsDir() {
				hasContainer = true
			}
		}
		if !hasContainer {
			return apperr.Unsupported("invalid EPUB: ZIP archive is missing META-INF/container.xml")
		}
	case CBZ, FBZ:
		zr, err := zip.NewReader(r, size)
		if err != nil || len(zr.File) == 0 || len(zr.File) > MaxZipValidateEntries {
			return apperr.Unsupported("invalid ZIP ebook archive")
		}
		for _, entry := range zr.File {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.Flags&0x1 != 0 {
				return apperr.New(422, "archive_encrypted", "ZIP archive contains encrypted entries")
			}
			if err := validateArchivePath(entry.Name); err != nil {
				return apperr.Unsupported("invalid ZIP archive entry path")
			}
		}
	case PDF:
		if !bytes.Contains(head, []byte("%PDF-")) {
			return apperr.Unsupported("invalid PDF: missing %PDF- header")
		}
	case CBR:
		if !bytes.HasPrefix(head, []byte("Rar!\x1a\x07")) {
			return apperr.Unsupported("invalid CBR: missing RAR header")
		}
	case MOBI, AZW, AZW3:
		if len(head) < 68 || string(head[60:68]) != "BOOKMOBI" {
			return apperr.Unsupported("invalid " + string(format) + ": missing BOOKMOBI header")
		}
	case FB2:
		trimmed := bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))
		if !strings.Contains(strings.ToLower(string(trimmed)), "<fictionbook") {
			return apperr.Unsupported("invalid FB2: missing <FictionBook> root element")
		}
	default:
		return apperr.Unsupported("unsupported book format: " + string(format))
	}
	return nil
}

// LooksLikeEPUBHeader reports whether head starts with an uncompressed EPUB OCF mimetype entry.
func LooksLikeEPUBHeader(head []byte) bool {
	return bytes.HasPrefix(head, []byte("PK\x03\x04")) &&
		bytes.Contains(head[:min(len(head), 128)], []byte("application/epub+zip"))
}

// SniffArchiveKind returns "rar", "7z", or "zip" when head starts with an unwrap-able archive
// signature (excluding EPUB OCF containers), or "" otherwise.
func SniffArchiveKind(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte("Rar!\x1a\x07")):
		return "rar"
	case bytes.HasPrefix(head, []byte("7z\xbc\xaf\x27\x1c")):
		return "7z"
	case bytes.HasPrefix(head, []byte("PK\x03\x04")) && !LooksLikeEPUBHeader(head):
		return "zip"
	default:
		return ""
	}
}

func hasUTF16BOM(head []byte) bool {
	return bytes.HasPrefix(head, []byte{0xFF, 0xFE}) || bytes.HasPrefix(head, []byte{0xFE, 0xFF})
}

func detectBinaryMagic(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte("PK\x03\x04")), bytes.HasPrefix(head, []byte("PK\x05\x06")):
		return "ZIP/EPUB"
	case bytes.HasPrefix(head, []byte("Rar!\x1a\x07")):
		return "RAR"
	case bytes.HasPrefix(head, []byte("7z\xbc\xaf\x27\x1c")):
		return "7Z"
	case bytes.HasPrefix(head, []byte("%PDF-")):
		return "PDF"
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "PNG"
	case bytes.HasPrefix(head, []byte{0xFF, 0xD8, 0xFF}):
		return "JPEG"
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return "GIF"
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		return "GZIP"
	case bytes.HasPrefix(head, []byte("\x7fELF")):
		return "ELF"
	case len(head) >= 68 && string(head[60:68]) == "BOOKMOBI":
		return "MOBI"
	default:
		return ""
	}
}

func scanForNonWhitespace(r io.Reader) error {
	var buf [4096]byte
	for {
		n, err := r.Read(buf[:])
		if n > 0 {
			if bytes.IndexByte(buf[:n], 0) >= 0 {
				return apperr.Unsupported("text file contains binary NUL bytes")
			}
			if hasNonWhitespace(buf[:n]) {
				return nil
			}
		}
		if err == io.EOF {
			return apperr.Unsupported("text file contains only whitespace")
		}
		if err != nil {
			return err
		}
	}
}

func hasNonWhitespace(b []byte) bool {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	return len(bytes.TrimSpace(b)) > 0
}

// LooksLikeHTML reports whether head begins with an HTML or DOCTYPE tag prefix.
func LooksLikeHTML(head []byte) bool {
	trimmed := bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(trimmed) {
		lower := strings.ToLower(strings.TrimSpace(string(trimmed[:min(len(trimmed), 512)])))
		return hasHTMLPrefix(lower)
	}
	lower := strings.ToLower(strings.TrimSpace(string(trimmed)))
	return hasHTMLPrefix(lower)
}

func hasHTMLPrefix(lower string) bool {
	return strings.HasPrefix(lower, "<!doctype html") ||
		strings.HasPrefix(lower, "<html") ||
		strings.HasPrefix(lower, "<head>") ||
		strings.HasPrefix(lower, "<head ")
}

// StreamDecodeTextToUTF8 decodes UTF-8, UTF-16LE/BE, GB18030, or Big5 text streams into UTF-8
// in bounded streaming fashion (no whole-file buffering), enforcing maxBytes on both raw input
// and decoded output.
func StreamDecodeTextToUTF8(r io.Reader, out io.Writer, maxBytes int64) (int64, error) {
	raw := &limitedRawReader{r: r, remaining: maxBytes}
	br := bufio.NewReaderSize(raw, 32*1024)
	var reader io.Reader = br
	if tr := detectStreamTextTransformer(br); tr != nil {
		reader = transform.NewReader(br, tr)
	}
	return copyBoundedStream(reader, out, maxBytes)
}

// limitedRawReader hard-fails once more than remaining raw bytes are read, while allowing an
// exact-length stream followed by EOF.
type limitedRawReader struct {
	r         io.Reader
	remaining int64
}

func (l *limitedRawReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n > 0 {
			return 0, apperr.New(422, "archive_bomb", "extracted entry exceeded safety limit")
		}
		return 0, err
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	if n > 0 && err == nil && l.remaining == 0 {
		// Peek one byte on the next Read (or return data now); no over-read here.
	}
	return n, err
}

func copyBoundedStream(r io.Reader, out io.Writer, maxBytes int64) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if total+int64(n) > maxBytes {
				return total, apperr.New(422, "archive_bomb", "decoded text exceeded safety limit")
			}
			written, werr := out.Write(buf[:n])
			total += int64(written)
			if werr != nil {
				return total, werr
			}
			if written != n {
				return total, io.ErrShortWrite
			}
		}
		if rerr == io.EOF {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}

func detectStreamTextTransformer(br *bufio.Reader) transform.Transformer {
	head, _ := br.Peek(4096)
	if len(head) == 0 {
		return nil
	}
	if bytes.HasPrefix(head, []byte{0xEF, 0xBB, 0xBF}) {
		_, _ = br.Discard(3)
		return nil
	}
	if bytes.HasPrefix(head, []byte{0xFF, 0xFE}) {
		return unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder()
	}
	if bytes.HasPrefix(head, []byte{0xFE, 0xFF}) {
		return unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewDecoder()
	}
	if prefixLooksUTF8(head) {
		return nil
	}
	if dec, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), head); err == nil && utf8.Valid(dec) {
		return simplifiedchinese.GB18030.NewDecoder()
	}
	if dec, _, err := transform.Bytes(traditionalchinese.Big5.NewDecoder(), head); err == nil && utf8.Valid(dec) {
		return traditionalchinese.Big5.NewDecoder()
	}
	return simplifiedchinese.GB18030.NewDecoder()
}

func prefixLooksUTF8(head []byte) bool {
	for range utf8.UTFMax {
		if utf8.Valid(head) {
			return true
		}
		if len(head) == 0 {
			return false
		}
		head = head[:len(head)-1]
	}
	return false
}

// DecodeTextBytesToUTF8 converts raw TXT bytes (UTF-8, UTF-16, GB18030, Big5) to UTF-8.
func DecodeTextBytesToUTF8(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		return raw[3:]
	}
	if bytes.HasPrefix(raw, []byte{0xFF, 0xFE}) {
		if dec, _, err := transform.Bytes(unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder(), raw); err == nil {
			return dec
		}
	}
	if bytes.HasPrefix(raw, []byte{0xFE, 0xFF}) {
		if dec, _, err := transform.Bytes(unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewDecoder(), raw); err == nil {
			return dec
		}
	}
	if utf8.Valid(raw) {
		return raw
	}
	if dec, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), raw); err == nil && utf8.Valid(dec) {
		return dec
	}
	if dec, _, err := transform.Bytes(traditionalchinese.Big5.NewDecoder(), raw); err == nil && utf8.Valid(dec) {
		return dec
	}
	return raw
}

func formatPriorityScore(f BookFormat) int {
	return 100 - sdkhash.FormatPriority(model.BookFormat(f))
}
