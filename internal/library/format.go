package library

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nwaples/rardecode/v2"

	"bookroom/internal/apperr"
)

// Format is a book format as Readest names it (`EXTS` in libs/document.ts) plus CBR.
type Format string

const (
	EPUB Format = "EPUB"
	PDF  Format = "PDF"
	MOBI Format = "MOBI"
	AZW  Format = "AZW"
	AZW3 Format = "AZW3"
	CBZ  Format = "CBZ"
	CBR  Format = "CBR"
	FB2  Format = "FB2"
	FBZ  Format = "FBZ"
	TXT  Format = "TXT"
	MD   Format = "MD"
)

var formatByExt = map[string]Format{
	"epub": EPUB, "pdf": PDF, "mobi": MOBI, "azw": AZW, "azw3": AZW3, "cbz": CBZ, "cbr": CBR,
	"fb2": FB2, "fbz": FBZ, "txt": TXT, "md": MD,
}

var supportedFormats = []Format{EPUB, PDF, MOBI, AZW, AZW3, CBZ, CBR, FB2, FBZ, TXT, MD}

// SupportedFormats returns all supported book formats in canonical display order.
func SupportedFormats() []Format { return slices.Clone(supportedFormats) }

var mimeByFormat = map[Format]string{
	EPUB: "application/epub+zip",
	PDF:  "application/pdf",
	MOBI: "application/x-mobipocket-ebook",
	AZW:  "application/vnd.amazon.ebook",
	AZW3: "application/vnd.amazon.mobi8-ebook",
	CBZ:  "application/vnd.comicbook+zip",
	CBR:  "application/vnd.comicbook-rar",
	FB2:  "application/x-fictionbook+xml",
	FBZ:  "application/x-zip-compressed-fb2",
	TXT:  "text/plain; charset=utf-8",
	MD:   "text/markdown; charset=utf-8",
}

// FormatOf derives the format from a file name; ok is false for unsupported extensions.
func FormatOf(name string) (Format, bool) {
	f, ok := formatByExt[strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")]
	return f, ok
}

// Ext is the lowercase file extension of a format.
func (f Format) Ext() string { return strings.ToLower(string(f)) }

// MIME is the media type served for a format.
func (f Format) MIME() string {
	if m, ok := mimeByFormat[f]; ok {
		return m
	}
	return "application/octet-stream"
}

// ValidateBookFile verifies basic magic bytes and archive structure before ingesting a file so that
// HTML error pages or malformed archives are rejected with 415 Unsupported Media Type.
func ValidateBookFile(path string, format Format) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var buf [4096]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}
	head := buf[:n]
	if isBinaryFormat(format) && (looksLikeHTML(head) || looksLikeChallengeHTML(head)) {
		return apperr.Unsupported("file appears to be HTML, not a valid " + string(format))
	}
	switch format {
	case TXT:
		if looksLikeHTML(head) || looksLikeChallengeHTML(head) {
			return apperr.Unsupported("file appears to be HTML, not a valid TXT")
		}
		if isEmptyOrWhitespaceTXT(f, head) {
			return apperr.Unsupported("TXT file is empty or whitespace-only")
		}
	case EPUB:
		zr, err := zip.OpenReader(path)
		if err != nil {
			return apperr.Unsupported("invalid EPUB archive")
		}
		defer zr.Close()
		if len(zr.File) > maxZIPEntries {
			return apperr.Unsupported("EPUB archive has too many entries")
		}
		hasContainer := false
		for _, entry := range zr.File {
			if entry.Name == "META-INF/container.xml" && !entry.FileInfo().IsDir() {
				hasContainer = true
				break
			}
		}
		if !hasContainer {
			return apperr.Unsupported("invalid EPUB: missing META-INF/container.xml")
		}
	case CBZ, FBZ:
		zr, err := zip.OpenReader(path)
		if err != nil {
			return apperr.Unsupported("invalid ZIP archive")
		}
		defer zr.Close()
		if len(zr.File) > maxZIPEntries {
			return apperr.Unsupported("archive has too many entries")
		}
	case PDF:
		if !bytes.Contains(head, []byte("%PDF-")) {
			return apperr.Unsupported("invalid PDF: missing %PDF- header")
		}
	case CBR:
		if !bytes.HasPrefix(head, []byte("Rar!\x1a\x07")) {
			return apperr.Unsupported("invalid CBR: missing RAR header")
		}
		if err := walkRAR(context.Background(), path, func(*rardecode.FileHeader, io.Reader) error { return nil }); err != nil {
			if errors.Is(err, errTooManyRAREntries) {
				return apperr.Unsupported("CBR archive has too many entries")
			}
			if errors.Is(err, errRARBudgetExceeded) {
				return apperr.Unsupported("CBR archive exceeds decompression limit")
			}
		}
	}
	return nil
}

func isBinaryFormat(format Format) bool {
	return format != TXT && format != MD
}

func looksLikeHTML(head []byte) bool {
	trimmed := strings.ToLower(strings.TrimSpace(string(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")))))
	return strings.HasPrefix(trimmed, "<!doctype html") ||
		strings.HasPrefix(trimmed, "<html") ||
		strings.HasPrefix(trimmed, "<head")
}

func looksLikeChallengeHTML(head []byte) bool {
	low := strings.ToLower(string(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))))
	if strings.Contains(low, "cdn-cgi/challenge-platform") ||
		strings.Contains(low, "cf-browser-verification") ||
		strings.Contains(low, "cf_chl_opt") {
		return true
	}
	return strings.Contains(low, "<title>") &&
		(strings.Contains(low, "just a moment") || strings.Contains(low, "attention required"))
}

func isEmptyOrWhitespaceTXT(f *os.File, head []byte) bool {
	if strings.TrimSpace(string(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")))) != "" {
		return false
	}
	var chunk [4096]byte
	for {
		n, err := f.Read(chunk[:])
		if n > 0 && strings.TrimSpace(string(chunk[:n])) != "" {
			return false
		}
		if err != nil {
			return true
		}
	}
}
