package library

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nwaples/rardecode/v2"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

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
	_, err := validateBookFile(ctx, path, format, false)
	return err
}

// ValidateAndParse validates and extracts metadata in one pass (F-18): for
// ZIP-backed formats the archive is opened once and the budget check, deep
// active-content inspection and metadata/cover extraction share that reader,
// instead of the previous packager-scan + library-scan + parseEPUB triple open.
func ValidateAndParse(ctx context.Context, path string, format Format, originalName string) (Metadata, error) {
	m, err := validateBookFile(ctx, path, format, true)
	if err != nil {
		return Metadata{}, err
	}
	if format != EPUB && format != CBZ {
		m = Parse(ctx, path, format, originalName)
		return m, nil
	}
	return finishMetadata(m, originalName), nil
}

func validateBookFile(ctx context.Context, path string, format Format, wantMetadata bool) (Metadata, error) {
	if err := ctx.Err(); err != nil {
		return Metadata{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return Metadata{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Metadata{}, err
	}
	// ZIP-backed formats: one zip.NewReader serves budget + deep inspection
	// (+ metadata). Other formats keep the shared packager baseline.
	if format == EPUB || format == CBZ || format == FBZ {
		if st.Size() <= 0 {
			return Metadata{}, apperr.Unsupported("book file is empty")
		}
		var headBuf [512]byte
		n, _ := io.ReadFull(io.NewSectionReader(f, 0, st.Size()), headBuf[:])
		if looksLikeHTML(headBuf[:n]) || looksLikeChallengeHTML(headBuf[:n]) {
			return Metadata{}, apperr.Unsupported("file appears to be HTML, not a valid " + string(format))
		}
		zr, err := zip.NewReader(f, st.Size())
		if err != nil || len(zr.File) == 0 {
			return Metadata{}, apperr.Unsupported("invalid " + string(format) + " archive")
		}
		if err := packager.ValidateZipEntries(ctx, zr, st.Size()); err != nil {
			return Metadata{}, err
		}
		for _, entry := range zr.File {
			if !validateZipEntryPath(entry.Name) {
				return Metadata{}, apperr.Unsupported("invalid archive entry path")
			}
		}
		switch format {
		case EPUB:
			pkg, files, opfPath, err := validateEPUBArchive(ctx, zr)
			if err != nil {
				return Metadata{}, err
			}
			if wantMetadata {
				return epubMetadata(ctx, pkg, files, opfPath), nil
			}
		case CBZ, FBZ:
			// Active content hiding in a comic/FB2 container: scan markup
			// entries (SVG pages, HTML, the FB2 document inside FBZ).
			if err := scanZipMarkupEntries(ctx, zr); err != nil {
				return Metadata{}, err
			}
			if format == CBZ && wantMetadata {
				m, _ := parseCBZZip(ctx, zr)
				return m, nil
			}
		}
		return Metadata{}, nil
	}
	if err := packager.ValidateBookReaderAtContext(ctx, f, st.Size(), packager.BookFormat(format)); err != nil {
		return Metadata{}, err
	}
	var buf [4096]byte
	n, err := io.ReadFull(io.NewSectionReader(f, 0, st.Size()), buf[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return Metadata{}, err
	}
	head := buf[:n]
	if isBinaryFormat(format) && (looksLikeHTML(head) || looksLikeChallengeHTML(head)) {
		return Metadata{}, apperr.Unsupported("file appears to be HTML, not a valid " + string(format))
	}
	switch format {
	case TXT:
		if looksLikeHTML(head) || looksLikeChallengeHTML(head) {
			return Metadata{}, apperr.Unsupported("file appears to be HTML, not a valid TXT")
		}
		if isEmptyOrWhitespaceTXT(f, head) {
			return Metadata{}, apperr.Unsupported("TXT file is empty or whitespace-only")
		}
	case FB2:
		if looksLikeHTML(head) || looksLikeChallengeHTML(head) {
			return Metadata{}, apperr.Unsupported("FB2 file contains disallowed HTML or script content")
		}
		// Full-file streaming scan (was: first 4KiB only, B-11).
		active, err := scanActiveStream(ctx, io.NewSectionReader(f, 0, st.Size()), st.Size())
		if err != nil {
			return Metadata{}, err
		}
		if active {
			return Metadata{}, apperr.Unsupported("FB2 file contains disallowed HTML or script content")
		}
	case PDF:
		if !bytes.Contains(head, []byte("%PDF-")) {
			return Metadata{}, apperr.Unsupported("invalid PDF: missing %PDF- header")
		}
	case CBR:
		if !bytes.HasPrefix(head, []byte("Rar!\x1a\x07")) {
			return Metadata{}, apperr.Unsupported("invalid CBR: missing RAR header")
		}
		if err := walkRAR(ctx, path, func(*rardecode.FileHeader, io.Reader) error { return nil }); err != nil {
			if errors.Is(err, errTooManyRAREntries) {
				return Metadata{}, apperr.Unsupported("CBR archive has too many entries")
			}
			if errors.Is(err, errRARBudgetExceeded) {
				return Metadata{}, apperr.Unsupported("CBR archive exceeds decompression limit")
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Metadata{}, ctxErr
			}
		}
	}
	return Metadata{}, nil
}

// scanZipMarkupEntries stream-scans markup entries inside CBZ/FBZ containers.
func scanZipMarkupEntries(ctx context.Context, zr *zip.Reader) error {
	const maxEntry = 64 << 20
	const maxTotal = 128 << 20
	var total int64
	for _, entry := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.FileInfo().IsDir() {
			continue
		}
		switch strings.ToLower(path.Ext(entry.Name)) {
		case ".fb2", ".xhtml", ".html", ".htm", ".svg", ".xml":
		default:
			continue
		}
		if entry.UncompressedSize64 > maxEntry {
			return apperr.Unsupported("archive content document exceeds inspection limit")
		}
		total += int64(entry.UncompressedSize64)
		if total > maxTotal {
			return apperr.Unsupported("archive content exceeds inspection limit")
		}
		rc, err := entry.Open()
		if err != nil {
			return apperr.Unsupported("unreadable archive entry")
		}
		active, err := scanActiveStream(ctx, rc, maxEntry)
		rc.Close()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return apperr.Unsupported("unreadable archive entry")
		}
		if active {
			return apperr.Unsupported("archive contains active script or unsafe HTML payload")
		}
	}
	return nil
}

// scanActiveStream streams r through the active-content scanner in bounded
// chunks (UTF-16 BOM input is transcoded first), checking ctx per chunk and
// refusing more than maxBytes of (decoded) input. Returns bytes consumed via
// the active verdict only; callers needing counts wrap r themselves.
func scanActiveStream(ctx context.Context, r io.Reader, maxBytes int64) (bool, error) {
	br := bufio.NewReaderSize(r, 32<<10)
	var reader io.Reader = br
	if bom, _ := br.Peek(2); len(bom) == 2 &&
		((bom[0] == 0xFF && bom[1] == 0xFE) || (bom[0] == 0xFE && bom[1] == 0xFF)) {
		reader = transform.NewReader(br, unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder())
	}
	sc := newActiveContentScanner()
	buf := make([]byte, 32<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, err := reader.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				return false, apperr.Unsupported("content exceeds inspection limit")
			}
			sc.write(buf[:n])
			if sc.active() {
				return true, nil
			}
		}
		if err == io.EOF {
			return sc.active(), nil
		}
		if err != nil {
			return false, err
		}
	}
}

// scanCSSStream is scanActiveStream for stylesheet entries.
func scanCSSStream(ctx context.Context, r io.Reader, maxBytes int64) (bool, error) {
	buf := make([]byte, 32<<10)
	var total int64
	tail := ""
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, err := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				return false, apperr.Unsupported("content exceeds inspection limit")
			}
			combined := tail + normaliseCSS(string(buf[:n]))
			if unsafeCSS(combined) {
				return true, nil
			}
			if len(combined) > 128 {
				combined = combined[len(combined)-128:]
			}
			tail = combined
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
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

func validateZipEntryPath(name string) bool {
	if strings.ContainsRune(name, '\\') {
		return false
	}
	return packager.ValidateArchiveEntryPath(name) == nil
}

func validateEPUBArchive(ctx context.Context, zr *zip.Reader) (*opfPackage, map[string]*zip.File, string, error) {
	files := make(map[string]*zip.File, len(zr.File))
	for _, entry := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, nil, "", err
		}
		if !validateZipEntryPath(entry.Name) {
			return nil, nil, "", apperr.Unsupported("invalid EPUB: unsafe archive entry path")
		}
		files[entry.Name] = entry
	}
	if mt := files["mimetype"]; mt != nil && !mt.FileInfo().IsDir() {
		rc, err := mt.Open()
		if err != nil {
			return nil, nil, "", apperr.Unsupported("invalid EPUB: unreadable mimetype")
		}
		b, err := io.ReadAll(io.LimitReader(rc, 256))
		rc.Close()
		if err != nil || strings.TrimSpace(string(b)) != "application/epub+zip" {
			return nil, nil, "", apperr.Unsupported("invalid EPUB: invalid mimetype")
		}
	}
	containerFile := files["META-INF/container.xml"]
	if containerFile == nil || containerFile.FileInfo().IsDir() {
		return nil, nil, "", apperr.Unsupported("invalid EPUB: missing META-INF/container.xml")
	}
	var c epubContainer
	if err := decodeXML(containerFile, &c); err != nil {
		return nil, nil, "", apperr.Unsupported("invalid EPUB: malformed META-INF/container.xml")
	}
	opfPath := ""
	for _, rf := range c.Rootfiles {
		if rf.MediaType == "" || rf.MediaType == "application/oebps-package+xml" {
			opfPath = strings.TrimSpace(rf.FullPath)
			break
		}
	}
	if opfPath == "" || !validateZipEntryPath(opfPath) {
		return nil, nil, "", apperr.Unsupported("invalid EPUB: missing OPF rootfile")
	}
	opfPath = path.Clean(opfPath)
	opfFile := files[opfPath]
	if opfFile == nil || opfFile.FileInfo().IsDir() {
		return nil, nil, "", apperr.Unsupported("invalid EPUB: OPF package entry missing")
	}
	var pkg opfPackage
	if err := decodeXML(opfFile, &pkg); err != nil {
		return nil, nil, "", apperr.Unsupported("invalid EPUB: malformed OPF package")
	}

	// Entries to inspect: every spine item (whatever its extension or declared
	// media type — a renamed chapter with a lying manifest is still rendered),
	// manifest content documents, and content-looking extensions anywhere.
	inspect := map[string]bool{}
	cssInspect := map[string]bool{}
	opfDir := path.Dir(opfPath)
	byID := map[string]int{}
	for i, it := range pkg.Manifest {
		byID[it.ID] = i
		mt := strings.ToLower(strings.TrimSpace(it.MediaType))
		if strings.Contains(mt, "javascript") || strings.Contains(mt, "ecmascript") {
			return nil, nil, "", apperr.Unsupported("invalid EPUB: script manifest entries are not allowed")
		}
		f := lookupEPUBEntry(files, opfDir, it.Href)
		if f == nil {
			continue
		}
		switch mt {
		case "application/xhtml+xml", "text/html", "image/svg+xml", "application/smil+xml":
			inspect[f.Name] = true
		case "text/css":
			cssInspect[f.Name] = true
		}
	}
	for _, ref := range pkg.Spine {
		if i, ok := byID[ref.IDRef]; ok {
			if f := lookupEPUBEntry(files, opfDir, pkg.Manifest[i].Href); f != nil {
				inspect[f.Name] = true
			}
		}
	}

	const maxEPUBInspectEntry = 16 << 20
	const maxEPUBInspectTotal = 64 << 20
	var totalDeclared int64
	for _, entry := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, nil, "", err
		}
		if entry.FileInfo().IsDir() {
			continue
		}
		ext := strings.ToLower(path.Ext(entry.Name))
		if ext == ".js" || ext == ".mjs" {
			return nil, nil, "", apperr.Unsupported("invalid EPUB: script files are not allowed")
		}
		isCSS := cssInspect[entry.Name] || ext == ".css"
		isContent := inspect[entry.Name] || ext == ".xhtml" || ext == ".html" ||
			ext == ".htm" || ext == ".svg" || ext == ".xml" || ext == ".ncx" || ext == ".opf" || ext == ".smil"
		if !isCSS && !isContent {
			continue
		}
		if entry.UncompressedSize64 > maxEPUBInspectEntry {
			return nil, nil, "", apperr.Unsupported("invalid EPUB: content document exceeds inspection limit")
		}
		totalDeclared += int64(entry.UncompressedSize64)
		if totalDeclared > maxEPUBInspectTotal {
			return nil, nil, "", apperr.Unsupported("invalid EPUB: archive content exceeds inspection limit")
		}
		rc, err := entry.Open()
		if err != nil {
			return nil, nil, "", apperr.Unsupported("invalid EPUB: unreadable content document")
		}
		var active bool
		if isCSS && !isContent {
			active, err = scanCSSStream(ctx, rc, maxEPUBInspectEntry)
		} else {
			active, err = scanActiveStream(ctx, rc, maxEPUBInspectEntry)
		}
		rc.Close()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, nil, "", ctxErr
			}
			return nil, nil, "", apperr.Unsupported("invalid EPUB: unreadable content document")
		}
		if active {
			return nil, nil, "", apperr.Unsupported("invalid EPUB: active script or unsafe HTML payload is not allowed")
		}
	}
	return &pkg, files, opfPath, nil
}
