package library

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nwaples/rardecode/v2"
	"golang.org/x/text/encoding/simplifiedchinese"

	"bookroom/internal/apperr"
	"bookroom/internal/hash"
	"bookroom/internal/model"
	"bookroom/internal/packager"
	"bookroom/internal/store/db"
)

// Format is a book format as Readest names it (`EXTS` in libs/document.ts) plus CBR.
type Format string

const (
	EPUB Format = Format(model.BookFormatEPUB)
	PDF  Format = Format(model.BookFormatPDF)
	MOBI Format = Format(model.BookFormatMOBI)
	AZW  Format = Format(model.BookFormatAZW)
	AZW3 Format = Format(model.BookFormatAZW3)
	CBZ  Format = Format(model.BookFormatCBZ)
	CBR  Format = Format(model.BookFormatCBR)
	FB2  Format = Format(model.BookFormatFB2)
	FBZ  Format = Format(model.BookFormatFBZ)
	TXT  Format = Format(model.BookFormatTXT)
	MD   Format = Format(model.BookFormatMD)
)

var formatByExt = map[string]Format{
	"epub": EPUB, "pdf": PDF, "mobi": MOBI, "azw": AZW, "azw3": AZW3, "cbz": CBZ, "cbr": CBR,
	"fb2": FB2, "fbz": FBZ, "txt": TXT, "md": MD,
}

var supportedFormats = []Format{EPUB, PDF, MOBI, AZW, AZW3, CBZ, CBR, FB2, FBZ, TXT, MD}

// SupportedFormats returns all supported book formats in canonical display order.
func SupportedFormats() []Format { return slices.Clone(supportedFormats) }

// FormatPriority returns the priority rank of format f (smaller is higher priority),
// delegating to bookroom-sdk/hash.FormatPriority as the single ecosystem SSoT.
func FormatPriority(f Format) int {
	return hash.FormatPriority(model.BookFormat(f))
}

// CompareFormats orders formats by primary-edition preference (`EPUB > AZW3 > MOBI > AZW > ... > TXT > MD > CBR`).
func CompareFormats(a, b Format) int {
	return hash.CompareFormats(model.BookFormat(a), model.BookFormat(b))
}

// CompareFormatPaths compares two file paths by their book format priority, breaking ties lexicographically.
// Used by `cmd/bookroom import` so higher-priority formats (such as EPUB) create works before TXT/PDF siblings.
func CompareFormatPaths(pathA, pathB string) int {
	fa, okA := FormatOf(pathA)
	fb, okB := FormatOf(pathB)
	if okA && okB {
		if c := CompareFormats(fa, fb); c != 0 {
			return c
		}
	} else if okA != okB {
		if okA {
			return -1
		}
		return 1
	}
	return cmp.Compare(pathA, pathB)
}

// CompareLibraryFiles orders two physical files of a work by format priority, then created_at DESC, then hash ASC.
func CompareLibraryFiles(a, b db.LibraryBook) int {
	if c := CompareFormats(Format(a.Format), Format(b.Format)); c != 0 {
		return c
	}
	if c := cmp.Compare(b.CreatedAt, a.CreatedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.Hash, b.Hash)
}

// SortWorkFiles returns a copy of files ordered with primaryHash first, followed by CompareLibraryFiles.
func SortWorkFiles(files []db.LibraryBook, primaryHash string) []db.LibraryBook {
	out := slices.Clone(files)
	slices.SortFunc(out, func(a, b db.LibraryBook) int {
		ap := a.Hash == primaryHash
		bp := b.Hash == primaryHash
		if ap != bp {
			if ap {
				return -1
			}
			return 1
		}
		return CompareLibraryFiles(a, b)
	})
	return out
}

// PickBestWorkFile computes the effective primary_hash and validated pinned_hash across a work's files.
func PickBestWorkFile(files []db.LibraryBook, pinnedHash *string) (primaryHash string, validPin *string) {
	if len(files) == 0 {
		return "", nil
	}
	if pinnedHash != nil && *pinnedHash != "" {
		for i := range files {
			if files[i].Hash == *pinnedHash {
				p := *pinnedHash
				return p, &p
			}
		}
	}
	best := files[0]
	for i := 1; i < len(files); i++ {
		if CompareLibraryFiles(files[i], best) < 0 {
			best = files[i]
		}
	}
	return best.Hash, nil
}

// PickBestReadestFile returns the highest-priority file in files that Readest can open (excluding CBR),
// honoring pinnedHash when the pinned file is Readest-openable. Returns nil when all files are CBR.
func PickBestReadestFile(files []db.LibraryBook, pinnedHash *string) *db.LibraryBook {
	if pinnedHash != nil && *pinnedHash != "" {
		for i := range files {
			if files[i].Hash == *pinnedHash && ReadestCanOpen(files[i].Format) {
				cp := files[i]
				return &cp
			}
		}
	}
	var best *db.LibraryBook
	for i := range files {
		if !ReadestCanOpen(files[i].Format) {
			continue
		}
		if best == nil || CompareLibraryFiles(files[i], *best) < 0 {
			cp := files[i]
			best = &cp
		}
	}
	return best
}

// PickRepresentativeFile chooses the file projected onto top-level Book fields for collection and work routes.
// When formatFilter is non-empty, it picks the best matching file of that format (preferring primaryHash if it
// already has that format); otherwise it picks primaryHash.
func PickRepresentativeFile(files []db.LibraryBook, primaryHash, formatFilter string) db.LibraryBook {
	if len(files) == 0 {
		return db.LibraryBook{Hash: primaryHash}
	}
	if formatFilter != "" {
		for i := range files {
			if files[i].Hash == primaryHash && strings.EqualFold(files[i].Format, formatFilter) {
				return files[i]
			}
		}
		var best *db.LibraryBook
		for i := range files {
			if strings.EqualFold(files[i].Format, formatFilter) {
				if best == nil || CompareLibraryFiles(files[i], *best) < 0 {
					best = &files[i]
				}
			}
		}
		if best != nil {
			return *best
		}
	}
	for i := range files {
		if files[i].Hash == primaryHash {
			return files[i]
		}
	}
	sorted := SortWorkFiles(files, primaryHash)
	return sorted[0]
}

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
	return ValidateBookFileContext(context.Background(), path, format)
}

// ValidateBookFileContext is ValidateBookFile with cancellation support. Basic magic/archive
// checks are delegated to packager so every entry point shares one validation baseline, followed
// by library-specific deep inspection (EPUB OPF/scripts, FB2 active content, RAR budget walk).
func ValidateBookFileContext(ctx context.Context, path string, format Format) error {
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
	if err := packager.ValidateBookReaderAtContext(ctx, f, st.Size(), packager.BookFormat(format)); err != nil {
		return err
	}
	var buf [4096]byte
	n, err := io.ReadFull(io.NewSectionReader(f, 0, st.Size()), buf[:])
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
		if err := ctx.Err(); err != nil {
			return err
		}
		zr, err := zip.OpenReader(path)
		if err != nil {
			return apperr.Unsupported("invalid EPUB archive")
		}
		defer zr.Close()
		if err := validateEPUBArchive(zr); err != nil {
			return err
		}
	case CBZ, FBZ:
		if err := ctx.Err(); err != nil {
			return err
		}
		zr, err := zip.OpenReader(path)
		if err != nil {
			return apperr.Unsupported("invalid ZIP archive")
		}
		defer zr.Close()
		if len(zr.File) > maxZIPEntries {
			return apperr.Unsupported("archive has too many entries")
		}
		for _, entry := range zr.File {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !validateZipEntryPath(entry.Name) {
				return apperr.Unsupported("invalid archive entry path")
			}
		}
	case FB2:
		if looksLikeHTML(head) || looksLikeChallengeHTML(head) || containsActiveHTMLScript(head) {
			return apperr.Unsupported("FB2 file contains disallowed HTML or script content")
		}
	case PDF:
		if !bytes.Contains(head, []byte("%PDF-")) {
			return apperr.Unsupported("invalid PDF: missing %PDF- header")
		}
	case CBR:
		if !bytes.HasPrefix(head, []byte("Rar!\x1a\x07")) {
			return apperr.Unsupported("invalid CBR: missing RAR header")
		}
		if err := walkRAR(ctx, path, func(*rardecode.FileHeader, io.Reader) error { return nil }); err != nil {
			if errors.Is(err, errTooManyRAREntries) {
				return apperr.Unsupported("CBR archive has too many entries")
			}
			if errors.Is(err, errRARBudgetExceeded) {
				return apperr.Unsupported("CBR archive exceeds decompression limit")
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
		}
	}
	return nil
}

// DetectSpoolFormat sniffs a spooled attachment's leading bytes for a supported format.
// It is only used to choose the file extension when the upstream sends no usable filename or
// content type; ValidateBookFile remains the final gate.
func DetectSpoolFormat(path string) (Format, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	var buf [4096]byte
	n, rerr := io.ReadFull(f, buf[:])
	if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
		return "", false
	}
	head := buf[:n]
	if len(head) == 0 {
		return "", false
	}
	if bytes.HasPrefix(head, []byte("%PDF-")) {
		return PDF, true
	}
	if len(head) >= 68 && bytes.HasPrefix(head[60:], []byte("BOOKMOBI")) {
		return MOBI, true
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")))
	if bytes.HasPrefix(trimmed, []byte("<FictionBook")) {
		return FB2, true
	}
	if bytes.HasPrefix(head, []byte("PK\x03\x04")) {
		if zr, zerr := zip.OpenReader(path); zerr == nil {
			defer zr.Close()
			for _, entry := range zr.File {
				if entry.Name != "mimetype" {
					continue
				}
				rc, oerr := entry.Open()
				if oerr != nil {
					break
				}
				mt := make([]byte, 64)
				mn, _ := io.ReadFull(rc, mt)
				_ = rc.Close()
				if strings.HasPrefix(strings.TrimSpace(string(mt[:mn])), "application/epub+zip") {
					return EPUB, true
				}
			}
		}
		return "", false
	}
	if bytes.HasPrefix(head, []byte("Rar!\x1a\x07")) || bytes.HasPrefix(head, []byte("7z\xbc\xaf\x27\x1c")) {
		return "", false
	}
	if looksLikeHTML(head) || looksLikeChallengeHTML(head) {
		return "", false
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return "", false
	}
	if validUTF8Prefix(head) {
		return TXT, true
	}
	if dec, derr := simplifiedchinese.GB18030.NewDecoder().Bytes(head); derr == nil && !bytes.ContainsRune(dec, utf8.RuneError) {
		return TXT, true
	}
	return "", false
}

// validUTF8Prefix reports whether head is UTF-8 text, tolerating an incomplete trailing rune
// from the fixed-size sniff window.
func validUTF8Prefix(head []byte) bool {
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

var (
	activeScriptTagRe  = regexp.MustCompile(`(?i)<\s*script(?:[\s>/]|$)`)
	activeEventAttrRe  = regexp.MustCompile(`(?i)<[a-z][^>]*\s+on(?:abort|afterprint|animation[a-z]*|auxclick|before[a-z]+|blur|canplay[a-z]*|change|click|close|contextmenu|copy|cuechange|cut|dblclick|drag[a-z]*|drop|durationchange|emptied|ended|error|focus[a-z]*|formdata|gotpointercapture|hashchange|input|invalid|key[a-z]+|load[a-z]*|lostpointercapture|message|mouse[a-z]+|offline|online|page[a-z]+|paste|pause|play[a-z]*|pointer[a-z]+|popstate|progress|ratechange|reset|resize|scroll[a-z]*|search|seek[a-z]*|select[a-z]*|slotchange|stalled|storage|submit|suspend|timeupdate|toggle|touch[a-z]+|transition[a-z]+|unload|volumechange|waiting|wheel)\s*=`)
	activeScriptHrefRe = regexp.MustCompile(`(?i)<[a-z][^>]*\s+(?:href|src|action|xlink:href|formaction)\s*=\s*(?:"\s*|'\s*)?(?:javascript|vbscript|data\s*:\s*text/html)\s*:`)
)

func containsActiveHTMLScript(b []byte) bool {
	return activeScriptTagRe.Match(b) || activeEventAttrRe.Match(b) || activeScriptHrefRe.Match(b)
}

func validateZipEntryPath(name string) bool {
	if strings.ContainsRune(name, '\\') {
		return false
	}
	return packager.ValidateArchiveEntryPath(name) == nil
}

func validateEPUBArchive(zr *zip.ReadCloser) error {
	if len(zr.File) > maxZIPEntries {
		return apperr.Unsupported("EPUB archive has too many entries")
	}
	files := make(map[string]*zip.File, len(zr.File))
	for _, entry := range zr.File {
		if !validateZipEntryPath(entry.Name) {
			return apperr.Unsupported("invalid EPUB: unsafe archive entry path")
		}
		files[entry.Name] = entry
	}
	if mt := files["mimetype"]; mt != nil && !mt.FileInfo().IsDir() {
		rc, err := mt.Open()
		if err != nil {
			return apperr.Unsupported("invalid EPUB: unreadable mimetype")
		}
		b, err := io.ReadAll(io.LimitReader(rc, 256))
		rc.Close()
		if err != nil || strings.TrimSpace(string(b)) != "application/epub+zip" {
			return apperr.Unsupported("invalid EPUB: invalid mimetype")
		}
	}
	containerFile := files["META-INF/container.xml"]
	if containerFile == nil || containerFile.FileInfo().IsDir() {
		return apperr.Unsupported("invalid EPUB: missing META-INF/container.xml")
	}
	var c epubContainer
	if err := decodeXML(containerFile, &c); err != nil {
		return apperr.Unsupported("invalid EPUB: malformed META-INF/container.xml")
	}
	opfPath := ""
	for _, rf := range c.Rootfiles {
		if rf.MediaType == "" || rf.MediaType == "application/oebps-package+xml" {
			opfPath = strings.TrimSpace(rf.FullPath)
			break
		}
	}
	if opfPath == "" || !validateZipEntryPath(opfPath) {
		return apperr.Unsupported("invalid EPUB: missing OPF rootfile")
	}
	opfPath = path.Clean(opfPath)
	opfFile := files[opfPath]
	if opfFile == nil || opfFile.FileInfo().IsDir() {
		return apperr.Unsupported("invalid EPUB: OPF package entry missing")
	}
	var pkg opfPackage
	if err := decodeXML(opfFile, &pkg); err != nil {
		return apperr.Unsupported("invalid EPUB: malformed OPF package")
	}

	activeManifest := map[string]bool{}
	opfDir := path.Dir(opfPath)
	for _, it := range pkg.Manifest {
		mt := strings.ToLower(strings.TrimSpace(it.MediaType))
		if strings.Contains(mt, "javascript") || strings.Contains(mt, "ecmascript") {
			return apperr.Unsupported("invalid EPUB: script manifest entries are not allowed")
		}
		if mt == "application/xhtml+xml" || mt == "text/html" || mt == "image/svg+xml" {
			if f := lookupEPUBEntry(files, opfDir, it.Href); f != nil {
				activeManifest[f.Name] = true
			}
		}
	}

	const maxEPUBInspectEntry = 16 << 20
	const maxEPUBInspectTotal = 64 << 20
	var totalRead int64
	for _, entry := range zr.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		ext := strings.ToLower(path.Ext(entry.Name))
		if ext == ".js" || ext == ".mjs" {
			return apperr.Unsupported("invalid EPUB: script files are not allowed")
		}
		if !activeManifest[entry.Name] && ext != ".xhtml" && ext != ".html" && ext != ".htm" && ext != ".svg" {
			continue
		}
		rc, err := entry.Open()
		if err != nil {
			return apperr.Unsupported("invalid EPUB: unreadable content document")
		}
		b, err := io.ReadAll(io.LimitReader(rc, maxEPUBInspectEntry+1))
		rc.Close()
		if err != nil {
			return apperr.Unsupported("invalid EPUB: unreadable content document")
		}
		if len(b) > maxEPUBInspectEntry {
			return apperr.Unsupported("invalid EPUB: content document exceeds inspection limit")
		}
		totalRead += int64(len(b))
		if totalRead > maxEPUBInspectTotal {
			return apperr.Unsupported("invalid EPUB: archive content exceeds inspection limit")
		}
		if containsActiveHTMLScript(b) {
			return apperr.Unsupported("invalid EPUB: active script or unsafe HTML payload is not allowed")
		}
	}
	return nil
}
