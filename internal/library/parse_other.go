package library

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nwaples/rardecode/v2"
	pdfapi "github.com/pdfcpu/pdfcpu/pkg/api"
)

const (
	pdfParseTimeout  = 10 * time.Second
	maxPDFParseBytes = 512 << 20
)

func init() {
	// pdfcpu would otherwise create ~/.config/pdfcpu on first use.
	pdfapi.DisableConfigDir()
}

func parsePDF(ctx context.Context, filePath string) (Metadata, error) {
	if err := ctx.Err(); err != nil {
		return Metadata{}, err
	}
	f, err := os.Open(filePath)
	if err != nil {
		return Metadata{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Metadata{}, err
	}
	if st.Size() > maxPDFParseBytes {
		return Metadata{}, errors.New("pdf exceeds maximum parse size")
	}
	pctx, cancel := context.WithTimeout(ctx, pdfParseTimeout)
	defer cancel()
	info, err := pdfapi.PDFInfo(pctx, f, path.Base(filePath), nil, false, nil)
	if err != nil {
		return Metadata{}, err
	}
	m := Metadata{Title: strings.TrimSpace(info.Title), Description: strings.TrimSpace(info.Subject)}
	if a := strings.TrimSpace(info.Author); a != "" {
		m.Authors = splitAuthors(a)
	}
	for _, k := range info.Keywords {
		m.Tags = append(m.Tags, strings.Split(k, ",")...)
	}
	if info.PageCount > 0 {
		m.PageCount = new(info.PageCount)
	}
	return m, nil
}

// splitAuthors splits an author string on the separators Calibre and PDF producers use.
func splitAuthors(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ';' || r == '&' || r == '、' })
}

// comicInfo is the ComicRack metadata file found in CBZ/CBR archives.
type comicInfo struct {
	Title       string `xml:"Title"`
	Series      string `xml:"Series"`
	Number      string `xml:"Number"`
	Summary     string `xml:"Summary"`
	Writer      string `xml:"Writer"`
	Publisher   string `xml:"Publisher"`
	Year        int    `xml:"Year"`
	Month       int    `xml:"Month"`
	Day         int    `xml:"Day"`
	LanguageISO string `xml:"LanguageISO"`
	Genre       string `xml:"Genre"`
	Tags        string `xml:"Tags"`
	PageCount   int    `xml:"PageCount"`
	GTIN        string `xml:"GTIN"`
}

func (ci *comicInfo) metadata() Metadata {
	m := Metadata{
		Title: strings.TrimSpace(ci.Title), Series: strings.TrimSpace(ci.Series),
		Description: StripHTML(ci.Summary), Publisher: strings.TrimSpace(ci.Publisher),
		Language: strings.TrimSpace(ci.LanguageISO), ISBN: ci.GTIN,
	}
	if m.Title == "" && m.Series != "" {
		m.Title = strings.TrimSpace(m.Series + " " + ci.Number)
	}
	if ci.Writer != "" {
		m.Authors = strings.Split(ci.Writer, ",")
	}
	if n, err := strconv.ParseFloat(strings.TrimSpace(ci.Number), 64); err == nil && m.Series != "" {
		m.SeriesIndex = &n
	}
	if ci.Year > 0 {
		m.Published = strconv.Itoa(ci.Year)
		if ci.Month > 0 {
			m.Published += "-" + twoDigits(ci.Month)
			if ci.Day > 0 {
				m.Published += "-" + twoDigits(ci.Day)
			}
		}
	}
	m.Tags = append(strings.Split(ci.Genre, ","), strings.Split(ci.Tags, ",")...)
	if ci.PageCount > 0 {
		m.PageCount = new(ci.PageCount)
	}
	return m
}

func twoDigits(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

func parseComicInfo(r io.Reader) (Metadata, error) {
	var ci comicInfo
	d := xml.NewDecoder(io.LimitReader(r, 1<<20))
	d.Strict = false
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := d.Decode(&ci); err != nil {
		return Metadata{}, err
	}
	return ci.metadata(), nil
}

func isRootComicInfo(name string) bool {
	return strings.EqualFold(path.Clean(strings.TrimLeft(name, "/")), "ComicInfo.xml")
}

func parseCBZ(ctx context.Context, filePath string) (Metadata, error) {
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return Metadata{}, err
	}
	defer zr.Close()
	return parseCBZZip(ctx, &zr.Reader)
}

func parseCBZZip(ctx context.Context, zr *zip.Reader) (Metadata, error) {
	if len(zr.File) > maxZIPEntries {
		return Metadata{}, errors.New("too many zip entries")
	}
	var m Metadata
	parsedComicInfo := false
	comicInfoIsRoot := false
	type zipPage struct {
		f   *zip.File
		key string
	}
	var pages []zipPage
	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		if f.FileInfo().IsDir() || hiddenEntry(f.Name) {
			continue
		}
		if strings.EqualFold(path.Base(f.Name), "ComicInfo.xml") {
			isRoot := isRootComicInfo(f.Name)
			if !parsedComicInfo || (isRoot && !comicInfoIsRoot) {
				if rc, err := f.Open(); err == nil {
					if parsed, perr := parseComicInfo(rc); perr == nil {
						m = parsed
						parsedComicInfo = true
						comicInfoIsRoot = isRoot
					}
					rc.Close()
				}
			}
		} else if imageExt(f.Name) != "" {
			pages = append(pages, zipPage{f: f, key: naturalKey(f.Name)})
		}
	}
	slices.SortFunc(pages, func(a, b zipPage) int { return cmpNaturalClean(a.key, b.key) })
	if len(pages) > 0 {
		if m.PageCount == nil {
			m.PageCount = new(len(pages))
		}
		if pages[0].f.UncompressedSize64 <= maxCoverBytes {
			if b, err := readZipFile(pages[0].f); err == nil {
				m.Cover, m.CoverExt = b, SniffImage(b)
			}
		}
	}
	return m, nil
}

// parseCBR walks the archive once: it tracks the natural-order first page and reads its cover bytes
// whenever a new smallest page name is observed, so the sequential RAR stream is never reopened.
func parseCBR(ctx context.Context, filePath string) (Metadata, error) {
	var m Metadata
	parsedComicInfo := false
	comicInfoIsRoot := false
	pageCount := 0
	bestKey := ""
	var coverData []byte
	coverExt := ""
	err := walkRAR(ctx, filePath, func(h *rardecode.FileHeader, r io.Reader) error {
		if h.IsDir || hiddenEntry(h.Name) {
			return nil
		}
		switch {
		case strings.EqualFold(path.Base(h.Name), "ComicInfo.xml"):
			isRoot := isRootComicInfo(h.Name)
			if !parsedComicInfo || (isRoot && !comicInfoIsRoot) {
				if parsed, perr := parseComicInfo(r); perr == nil {
					m = parsed
					parsedComicInfo = true
					comicInfoIsRoot = isRoot
				}
			}
		case imageExt(h.Name) != "":
			pageCount++
			key := naturalKey(h.Name)
			if bestKey == "" || cmpNaturalClean(key, bestKey) < 0 {
				bestKey = key
				coverData = nil
				coverExt = ""
				if h.UnPackedSize <= maxCoverBytes {
					if b, err := io.ReadAll(io.LimitReader(r, maxCoverBytes)); err == nil {
						coverData = b
						coverExt = SniffImage(b)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return m, err
	}
	if pageCount == 0 {
		return m, nil
	}
	if m.PageCount == nil {
		m.PageCount = new(pageCount)
	}
	if len(coverData) > 0 {
		m.Cover, m.CoverExt = coverData, coverExt
	}
	return m, nil
}

var (
	errTooManyRAREntries = errors.New("too many rar entries")
	errRARBudgetExceeded = errors.New("rar decompression budget exceeded")
)

type rarBudgetReader struct {
	ctx       context.Context
	r         io.Reader
	remaining *int64
	read      int64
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

// walkRAR walks a RAR/CBR archive once with three independent budgets (F-18):
// entry count, declared sizes (per-entry, total and ratio — counted for every
// entry, not just solid/first as before, so a non-solid bomb cannot slip past
// validation into the shared library), and actual decompressed bytes read or
// discarded for solid/unknown-size entries. ctx is honoured per entry and per
// read.
func walkRAR(ctx context.Context, filePath string, fn func(*rardecode.FileHeader, io.Reader) error) error {
	rc, err := rardecode.OpenReader(filePath, rardecode.MaxDictionarySize(64<<20))
	if err != nil {
		return err
	}
	defer rc.Close()
	entries := 0
	budget := int64(maxRARDecompressedBytes)
	var declaredTotal int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := rc.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		entries++
		if entries > maxRAREntries {
			return errTooManyRAREntries
		}
		if h.Mode()&os.ModeSymlink != 0 {
			return errRARBudgetExceeded
		}
		if !h.IsDir && !h.UnKnownSize {
			if h.UnPackedSize < 0 || h.UnPackedSize > 512<<20 {
				return errRARBudgetExceeded
			}
			declaredTotal += h.UnPackedSize
			if declaredTotal > 2<<30 {
				return errRARBudgetExceeded
			}
			if h.UnPackedSize > 4<<20 && (h.PackedSize == 0 || h.UnPackedSize/h.PackedSize > 100) {
				return errRARBudgetExceeded
			}
		}
		br := &rarBudgetReader{ctx: ctx, r: rc, remaining: &budget}
		if fn != nil {
			if err := fn(h, br); err != nil {
				return err
			}
		}
		// Solid entries must be decompressed to reach the next header, and
		// unknown-size entries must be read to find their end; both count
		// against the actual-decompression budget. Non-solid known-size
		// entries are skipped by seeking and only count as declared above.
		if !h.IsDir && (h.Solid || h.UnKnownSize) {
			if _, derr := io.Copy(io.Discard, br); derr != nil {
				if errors.Is(derr, errRARBudgetExceeded) {
					return errRARBudgetExceeded
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return derr
			}
		}
	}
}

func hiddenEntry(name string) bool {
	base := path.Base(name)
	return strings.HasPrefix(base, ".") || strings.HasPrefix(name, "__MACOSX/")
}

var (
	cjkTitleRe     = regexp.MustCompile(`《([^》]+)》(.*)`)
	labeledAuthor  = regexp.MustCompile(`作者\s*[：:\s]\s*(.+)$`)
	bracketedAuthr = regexp.MustCompile(`[\[(（【［]\s*([^\])）】］]+?)\s*[\])）】］]`)
)

// FilenameMetadata extracts a title and author from a file name, porting Readest's
// extractTxtFilenameMetadata (utils/txt.ts): `《书名》作者.txt`, `《书名》作者：X.txt`, `《书名》[X].txt`, and a
// labelled `作者：X` anywhere when there are no 《》. Without a match the base name is the title.
func FilenameMetadata(filename string) (title, author string) {
	base := path.Base(strings.ReplaceAll(filename, `\`, "/"))
	if ext := path.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	base = strings.TrimSpace(base)
	m := cjkTitleRe.FindStringSubmatch(base)
	if m == nil {
		return base, parseLabeledAuthor(base)
	}
	return strings.TrimSpace(m[1]), parseAuthorFragment(strings.TrimSpace(m[2]))
}

func parseLabeledAuthor(text string) string {
	if m := labeledAuthor.FindStringSubmatch(text); m != nil {
		return stripWrappingPunctuation(m[1])
	}
	return ""
}

func parseAuthorFragment(text string) string {
	if text == "" {
		return ""
	}
	if a := parseLabeledAuthor(text); a != "" {
		return a
	}
	if m := bracketedAuthr.FindStringSubmatch(text); m != nil {
		return stripWrappingPunctuation(m[1])
	}
	return stripWrappingPunctuation(text)
}

// stripWrappingPunctuation trims leading and trailing Unicode punctuation, symbols and spaces
// (JavaScript /^[\p{P}\p{S}\s]+|[\p{P}\p{S}\s]+$/gu).
func stripWrappingPunctuation(s string) string {
	return strings.TrimFunc(strings.TrimSpace(s), func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r)
	})
}
