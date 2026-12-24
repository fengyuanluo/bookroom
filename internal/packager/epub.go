// Package packager produces reproducible, typography-polished EPUB 3.2 files
// (with stable spine paths and non-UUID dc:identifier for Readest meta_hash/CFI stability)
// as well as one-shot static TXT snapshots and safe ZIP/RAR extraction.
package packager

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"strings"
	"time"
)

// FixedEpoch guarantees reproducible ZIP timestamps across serial rebuilds.
var FixedEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// EPUBMeta carries bibliographic metadata embedded in OPF and front-matter.
type EPUBMeta struct {
	Identifier   string // stable non-UUID identifier, e.g. "urn:bookroom:serial:wk_..."
	Title        string
	Author       string
	Authors      []string
	Description  string
	Language     string
	Publisher    string
	Published    string
	ISBN         string
	Tags         []string
	CoverBytes   []byte
	CoverMIME    string // e.g. "image/jpeg", "image/png", "image/gif", "image/webp"
	ChapterCount int    // optional: embedded in container.xml comment so serial appends never self-collide on partialMD5
	ContentTag   string // optional: deterministic content disambiguator for same-chapter-count rebuilds
}

// EPUBChapter represents one finalized chapter ready for deterministic EPUB packing.
type EPUBChapter struct {
	Index      int // 0-based stable index -> chapter-000001.xhtml
	Title      string
	CleanXHTML []byte // immutable finalized XHTML document bytes
}

const epubCSS = `body {
  font-family: "Noto Serif CJK SC", "Source Han Serif SC", "Songti SC", Georgia, serif;
  line-height: 1.75;
  margin: 0;
  padding: 0 4%;
  text-align: justify;
  word-break: break-word;
}
h1.chapter-title {
  font-size: 1.35em;
  font-weight: 600;
  line-height: 1.4;
  margin: 1.6em 0 1.2em 0;
  padding-bottom: 0.4em;
  border-bottom: 1px solid currentColor;
  opacity: 0.92;
  text-align: left;
}
p {
  text-indent: 2em;
  margin: 0 0 0.65em 0;
}
.title-page {
  margin-top: 12%;
  text-align: left;
}
.title-page h1 {
  font-size: 1.8em;
  margin: 0 0 0.4em 0;
  line-height: 1.3;
}
.title-page .author {
  font-size: 1.05em;
  opacity: 0.78;
  margin: 0 0 1.2em 0;
  text-indent: 0;
}
.title-page .tags {
  font-size: 0.9em;
  opacity: 0.7;
  margin: 0 0 1.4em 0;
  text-indent: 0;
}
.title-page .synopsis p {
  font-size: 0.95em;
  line-height: 1.7;
}
img {
  max-width: 100%;
  height: auto;
  display: block;
  margin: 0.8em auto;
}
`

// ChapterFilename returns the deterministic spine path for a 0-based chapter index.
func ChapterFilename(idx int) string {
	return fmt.Sprintf("chapters/chapter-%06d.xhtml", idx+1)
}

// BuildChapterXHTML cleans plain/lightly-marked chapter text into a deterministic EPUB 3.2 XHTML5 document
// and returns (xhtmlBytes, sha256Hex). Existing chapters stored in serial_chapters are reused verbatim
// so Readest/Foliate EPUB CFI highlights never drift on incremental serial updates.
// cleanXMLText strips characters forbidden by XML 1.0 (C0 controls except TAB/LF/CR,
// lone surrogates, and noncharacters outside the XML Char production).
func cleanXMLText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == 0x9 || r == 0xA || r == 0xD:
			return r
		case r >= 0x20 && r <= 0xD7FF:
			return r
		case r >= 0xE000 && r <= 0xFFFD:
			return r
		case r >= 0x10000 && r <= 0x10FFFF:
			return r
		default:
			return -1
		}
	}, s)
}

func BuildChapterXHTML(title, rawText string) ([]byte, string) {
	title = cleanXMLText(strings.TrimSpace(title))
	if title == "" {
		title = "未命名章节"
	}
	paras := normalizeParagraphs(rawText)

	var b strings.Builder
	b.Grow(len(rawText) + 512)
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE html>` + "\n")
	b.WriteString(`<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="zh-CN">` + "\n")
	b.WriteString(`<head><meta charset="utf-8"/><title>` + html.EscapeString(cleanXMLText(title)) + `</title><link rel="stylesheet" type="text/css" href="../styles/book.css"/></head>` + "\n")
	b.WriteString(`<body><section epub:type="chapter">` + "\n")
	b.WriteString(`<h1 class="chapter-title">` + html.EscapeString(cleanXMLText(title)) + `</h1>` + "\n")
	for _, p := range paras {
		b.WriteString(`<p>` + html.EscapeString(p) + `</p>` + "\n")
	}
	b.WriteString(`</section></body></html>` + "\n")

	out := []byte(b.String())
	sum := sha256.Sum256(out)
	return out, hex.EncodeToString(sum[:])
}

func normalizeParagraphs(raw string) []string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		// Trim ASCII spaces, tabs, and full-width Chinese spaces (U+3000) since CSS text-indent handles indentation cleanly.
		clean := cleanXMLText(strings.Trim(line, " \t\u3000\u00a0"))
		if clean == "" {
			continue
		}
		out = append(out, clean)
	}
	return out
}

// WriteReproducibleEPUB writes a standards-compliant EPUB 3.2 archive (with EPUB 2 toc.ncx fallback)
// using fixed ZIP timestamps and deterministic ordering.
func WriteReproducibleEPUB(w io.Writer, meta EPUBMeta, chapters []EPUBChapter) error {
	i := 0
	return WriteReproducibleEPUBStream(context.Background(), w, meta, func() (EPUBChapter, bool, error) {
		if i >= len(chapters) {
			return EPUBChapter{}, false, nil
		}
		ch := chapters[i]
		i++
		return ch, true, nil
	})
}

// EPUBChapterNext yields chapters one at a time for WriteReproducibleEPUBStream;
// ok=false ends the book. Returning chapters lazily (e.g. from a DB cursor) keeps
// peak memory at one chapter instead of the whole book (F-20).
type EPUBChapterNext func() (ch EPUBChapter, ok bool, err error)

// WriteReproducibleEPUBStream is WriteReproducibleEPUB with chapters pulled
// lazily and ctx checked per chapter. Output is byte-identical to the slice
// form for the same chapters: only (index,title) refs are retained for the
// nav/NCX/OPF written after the chapter entries.
func WriteReproducibleEPUBStream(ctx context.Context, w io.Writer, meta EPUBMeta, next EPUBChapterNext) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(meta.Title) == "" {
		meta.Title = "未命名作品"
	}
	meta.Language = strings.TrimSpace(cleanXMLText(meta.Language))
	if meta.Language == "" {
		meta.Language = "zh-CN"
	}
	if strings.TrimSpace(meta.Identifier) == "" {
		sum := sha256.Sum256([]byte(meta.Title + "|" + meta.Author))
		meta.Identifier = "urn:bookroom:book:" + hex.EncodeToString(sum[:12])
	}

	zw := zip.NewWriter(w)

	// 1. mimetype MUST be the first entry and stored uncompressed (EPUB OCF spec).
	mh := &zip.FileHeader{Name: "mimetype", Method: zip.Store, Modified: FixedEpoch}
	mw, err := zw.CreateHeader(mh)
	if err != nil {
		return err
	}
	if _, err := mw.Write([]byte("application/epub+zip")); err != nil {
		return err
	}

	writeEntry := func(name string, data []byte) error {
		fh := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: FixedEpoch}
		ew, err := zw.CreateHeader(fh)
		if err != nil {
			return err
		}
		_, err = ew.Write(data)
		return err
	}

	// 2. META-INF/container.xml
	// When ChapterCount (or ContentTag) is provided for serial EPUBs, embed a deterministic
	// XML comment inside container.xml (byte offset ~70, inside partialMD5's [0, 1024) window)
	// so appending a short chapter never produces a partialMD5 self-collision against an older revision.
	var containerXML string
	switch {
	case meta.ChapterCount > 0 && meta.ContentTag != "":
		containerXML = fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<!-- bookroom:chapters=%d rev=%s -->
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>
`, meta.ChapterCount, sanitizeXMLComment(meta.ContentTag))
	case meta.ChapterCount > 0:
		containerXML = fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<!-- bookroom:chapters=%d -->
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>
`, meta.ChapterCount)
	case meta.ContentTag != "":
		containerXML = fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<!-- bookroom:rev=%s -->
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>
`, sanitizeXMLComment(meta.ContentTag))
	default:
		containerXML = `<?xml version="1.0" encoding="utf-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>
`
	}
	if err := writeEntry("META-INF/container.xml", []byte(containerXML)); err != nil {
		return err
	}

	// 3. CSS stylesheet
	if err := writeEntry("OEBPS/styles/book.css", []byte(epubCSS)); err != nil {
		return err
	}

	// 4. Optional cover image & adaptive SVG cover page
	hasCover := len(meta.CoverBytes) > 0
	coverExt, coverMIME := detectCoverFormat(meta.CoverBytes, meta.CoverMIME)
	coverImgHref := "images/cover." + coverExt
	if hasCover {
		if err := writeEntry("OEBPS/"+coverImgHref, meta.CoverBytes); err != nil {
			return err
		}
		coverXHTML := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xml:lang="%s">
<head><meta charset="utf-8"/><title>封面</title><style>html,body{margin:0;padding:0;height:100%%;text-align:center;}svg{width:100%%;height:100%%;}</style></head>
<body><svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 600 900" preserveAspectRatio="xMidYMid meet"><image width="600" height="900" xlink:href="%s"/></svg></body>
</html>
`, html.EscapeString(cleanXMLText(meta.Language)), coverImgHref)
		if err := writeEntry("OEBPS/cover.xhtml", []byte(coverXHTML)); err != nil {
			return err
		}
	}

	// 5. Title & synopsis front-matter page
	if err := writeEntry("OEBPS/title.xhtml", buildTitlePageXHTML(meta)); err != nil {
		return err
	}

	// 6. Chapter XHTML files (verbatim bytes from CleanXHTML), streamed one at a time.
	var chapters []EPUBChapter // refs only: Index+Title, CleanXHTML dropped
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ch, ok, err := next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		data := ch.CleanXHTML
		if len(data) == 0 {
			data, _ = BuildChapterXHTML(ch.Title, "")
		}
		if err := writeEntry("OEBPS/"+ChapterFilename(ch.Index), data); err != nil {
			return err
		}
		chapters = append(chapters, EPUBChapter{Index: ch.Index, Title: ch.Title})
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 7. EPUB 3 nav.xhtml & EPUB 2 toc.ncx
	if err := writeEntry("OEBPS/nav.xhtml", buildNavXHTML(meta, chapters)); err != nil {
		return err
	}
	if err := writeEntry("OEBPS/toc.ncx", buildTocNCX(meta, chapters)); err != nil {
		return err
	}

	// 8. OEBPS/content.opf
	if err := writeEntry("OEBPS/content.opf", buildContentOPF(meta, chapters, hasCover, coverImgHref, coverMIME)); err != nil {
		return err
	}

	return zw.Close()
}

func sanitizeXMLComment(s string) string {
	s = cleanXMLText(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "--", "-")
	s = strings.TrimRight(s, "-")
	return s
}

func detectCoverFormat(data []byte, mime string) (string, string) {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "png", "image/png"
	case bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}):
		return "jpg", "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "gif", "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "webp", "image/webp"
	}
	return normalizeCoverMIME(mime)
}

func normalizeCoverMIME(mime string) (string, string) {
	m := strings.ToLower(strings.TrimSpace(mime))
	switch {
	case strings.Contains(m, "png"):
		return "png", "image/png"
	case strings.Contains(m, "gif"):
		return "gif", "image/gif"
	case strings.Contains(m, "webp"):
		return "webp", "image/webp"
	default:
		return "jpg", "image/jpeg"
	}
}

func buildTitlePageXHTML(meta EPUBMeta) []byte {
	lang := cleanXMLText(meta.Language)
	title := cleanXMLText(meta.Title)
	author := cleanXMLText(meta.Author)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n<!DOCTYPE html>\n")
	b.WriteString(`<html xmlns="http://www.w3.org/1999/xhtml" xml:lang="` + html.EscapeString(lang) + `">` + "\n")
	b.WriteString(`<head><meta charset="utf-8"/><title>` + html.EscapeString(title) + `</title><link rel="stylesheet" type="text/css" href="styles/book.css"/></head>` + "\n")
	b.WriteString(`<body><div class="title-page">` + "\n")
	b.WriteString(`<h1>` + html.EscapeString(title) + `</h1>` + "\n")
	if author != "" {
		b.WriteString(`<p class="author">` + html.EscapeString(author) + `</p>` + "\n")
	}
	if len(meta.Tags) > 0 {
		tags := make([]string, 0, len(meta.Tags))
		for _, t := range meta.Tags {
			if t = cleanXMLText(t); t != "" {
				tags = append(tags, t)
			}
		}
		if len(tags) > 0 {
			b.WriteString(`<p class="tags">` + html.EscapeString(strings.Join(tags, " · ")) + `</p>` + "\n")
		}
	}
	if desc := normalizeParagraphs(meta.Description); len(desc) > 0 {
		b.WriteString(`<div class="synopsis">` + "\n")
		for _, p := range desc {
			b.WriteString(`<p>` + html.EscapeString(cleanXMLText(p)) + `</p>` + "\n")
		}
		b.WriteString(`</div>` + "\n")
	}
	b.WriteString(`</div></body></html>` + "\n")
	return []byte(b.String())
}

func buildNavXHTML(meta EPUBMeta, chapters []EPUBChapter) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n<!DOCTYPE html>\n")
	b.WriteString(`<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="` + html.EscapeString(cleanXMLText(meta.Language)) + `">` + "\n")
	b.WriteString(`<head><meta charset="utf-8"/><title>目录</title></head><body>` + "\n")
	b.WriteString(`<nav epub:type="toc" id="toc"><h1>目录</h1><ol>` + "\n")
	b.WriteString(`<li><a href="title.xhtml">` + html.EscapeString(cleanXMLText(meta.Title)) + `</a></li>` + "\n")
	for _, ch := range chapters {
		b.WriteString(`<li><a href="` + ChapterFilename(ch.Index) + `">` + html.EscapeString(cleanXMLText(ch.Title)) + `</a></li>` + "\n")
	}
	b.WriteString(`</ol></nav></body></html>` + "\n")
	return []byte(b.String())
}

func buildTocNCX(meta EPUBMeta, chapters []EPUBChapter) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n")
	b.WriteString(`<ncx xmlns="http://www.daisy.org/z3986/2005/ncx/" version="2005-1">` + "\n")
	b.WriteString(`<head><meta name="dtb:uid" content="` + xmlEscape(meta.Identifier) + `"/><meta name="dtb:depth" content="1"/></head>` + "\n")
	b.WriteString(`<docTitle><text>` + xmlEscape(meta.Title) + `</text></docTitle><navMap>` + "\n")
	b.WriteString(`<navPoint id="nav-title" playOrder="1"><navLabel><text>` + xmlEscape(meta.Title) + `</text></navLabel><content src="title.xhtml"/></navPoint>` + "\n")
	for i, ch := range chapters {
		b.WriteString(fmt.Sprintf(`<navPoint id="nav-ch-%d" playOrder="%d"><navLabel><text>%s</text></navLabel><content src="%s"/></navPoint>`+"\n",
			i+1, i+2, xmlEscape(ch.Title), ChapterFilename(ch.Index)))
	}
	b.WriteString(`</navMap></ncx>` + "\n")
	return []byte(b.String())
}

func buildContentOPF(meta EPUBMeta, chapters []EPUBChapter, hasCover bool, coverHref, coverMIME string) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n")
	b.WriteString(`<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="bookid">` + "\n")
	b.WriteString(`<metadata xmlns:dc="http://purl.org/dc/elements/1.1/">` + "\n")
	b.WriteString(`  <dc:identifier id="bookid">` + xmlEscape(meta.Identifier) + `</dc:identifier>` + "\n")
	if isbn := strings.TrimSpace(meta.ISBN); isbn != "" {
		b.WriteString(`  <dc:identifier id="isbn">urn:isbn:` + xmlEscape(isbn) + `</dc:identifier>` + "\n")
	}
	b.WriteString(`  <dc:title>` + xmlEscape(meta.Title) + `</dc:title>` + "\n")
	if len(meta.Authors) > 0 {
		for _, a := range meta.Authors {
			if t := strings.TrimSpace(a); t != "" {
				b.WriteString(`  <dc:creator>` + xmlEscape(t) + `</dc:creator>` + "\n")
			}
		}
	} else if meta.Author != "" {
		b.WriteString(`  <dc:creator>` + xmlEscape(meta.Author) + `</dc:creator>` + "\n")
	}
	b.WriteString(`  <dc:language>` + xmlEscape(meta.Language) + `</dc:language>` + "\n")
	if meta.Description != "" {
		b.WriteString(`  <dc:description>` + xmlEscape(meta.Description) + `</dc:description>` + "\n")
	}
	if pub := strings.TrimSpace(meta.Publisher); pub != "" {
		b.WriteString(`  <dc:publisher>` + xmlEscape(pub) + `</dc:publisher>` + "\n")
	}
	if pubd := strings.TrimSpace(meta.Published); pubd != "" {
		b.WriteString(`  <dc:date>` + xmlEscape(pubd) + `</dc:date>` + "\n")
	}
	for _, tag := range meta.Tags {
		if t := strings.TrimSpace(tag); t != "" {
			b.WriteString(`  <dc:subject>` + xmlEscape(t) + `</dc:subject>` + "\n")
		}
	}
	b.WriteString(`  <meta property="dcterms:modified">` + FixedEpoch.Format("2006-01-02T15:04:05Z") + `</meta>` + "\n")
	if hasCover {
		b.WriteString(`  <meta name="cover" content="cover-image"/>` + "\n")
	}
	b.WriteString("</metadata>\n<manifest>\n")
	b.WriteString(`  <item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>` + "\n")
	b.WriteString(`  <item id="ncx" href="toc.ncx" media-type="application/x-dtbncx+xml"/>` + "\n")
	b.WriteString(`  <item id="css" href="styles/book.css" media-type="text/css"/>` + "\n")
	if hasCover {
		b.WriteString(fmt.Sprintf(`  <item id="cover-image" href="%s" media-type="%s" properties="cover-image"/>`+"\n", coverHref, coverMIME))
		b.WriteString(`  <item id="cover" href="cover.xhtml" media-type="application/xhtml+xml"/>` + "\n")
	}
	b.WriteString(`  <item id="title" href="title.xhtml" media-type="application/xhtml+xml"/>` + "\n")
	for _, ch := range chapters {
		b.WriteString(fmt.Sprintf(`  <item id="ch-%06d" href="%s" media-type="application/xhtml+xml"/>`+"\n", ch.Index+1, ChapterFilename(ch.Index)))
	}
	b.WriteString("</manifest>\n<spine toc=\"ncx\">\n")
	if hasCover {
		b.WriteString(`  <itemref idref="cover"/>` + "\n")
	}
	b.WriteString(`  <itemref idref="title"/>` + "\n")
	for _, ch := range chapters {
		b.WriteString(fmt.Sprintf(`  <itemref idref="ch-%06d"/>`+"\n", ch.Index+1))
	}
	b.WriteString(`</spine></package>` + "\n")
	return []byte(b.String())
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(cleanXMLText(s)))
	return buf.String()
}
