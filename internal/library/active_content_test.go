package library

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const testContainer = `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`

func buildTestEPUB(t *testing.T, opf string, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	write := func(name, body string) {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(body))
		require.NoError(t, err)
	}
	write("mimetype", "application/epub+zip")
	write("META-INF/container.xml", testContainer)
	write("OEBPS/content.opf", opf)
	for name, body := range files {
		write(name, body)
	}
	require.NoError(t, zw.Close())
	p := filepath.Join(t.TempDir(), "book.epub")
	require.NoError(t, os.WriteFile(p, buf.Bytes(), 0o600))
	return p
}

func opfFor(href, mediaType string) string {
	return `<?xml version="1.0"?><package xmlns="http://www.idpf.org/opf" xmlns:dc="http://purl.org/dc/elements/1.1/" version="3.0"><metadata><dc:title>T</dc:title></metadata>` +
		`<manifest><item id="c1" href="` + href + `" media-type="` + mediaType + `"/></manifest>` +
		`<spine><itemref idref="c1"/></spine></package>`
}

// F-18/B-11 regression: every bypass from the audit must be rejected, while
// benign prose/attributes keep passing.
func TestValidateEPUBRejectsActiveContentBypasses(t *testing.T) {
	payloads := map[string]string{
		"svg slash onload":     `<html><body><svg/onload=alert(1)></svg></body></html>`,
		"onbegin":              `<html><body><svg><animate onbegin="alert(1)"/></svg></body></html>`,
		"animate href":         `<html><body><svg><a><animate attributeName="href" values="javascript:alert(1)"/></a></svg></body></html>`,
		"object data html":     `<html><body><object data="data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg=="></object></body></html>`,
		"entity javascript":    `<html><body><a href="&#106;avascript:alert(1)">x</a></body></html>`,
		"hex entity + tab":     "<html><body><a href=\"&#x6a;ava&#x09;script:alert(1)\">x</a></body></html>",
		"control char scheme":  "<html><body><a href=\"\x01javascript:alert(1)\">x</a></body></html>",
		"iframe":               `<html><body><iframe src="https://example.invalid/x"></iframe></body></html>`,
		"form action js":       `<html><body><form action="javascript:alert(1)"><input type="submit"/></form></body></html>`,
		"meta refresh":         `<html><head><meta http-equiv="refresh" content="0;url=javascript:alert(1)"/></head></html>`,
		"base href":            `<html><head><base href="https://example.invalid/"/></head></html>`,
		"embed":                `<html><body><embed src="x.swf"/></body></html>`,
		"set href":             `<html><body><svg><a><set attributeName="href" to="javascript:alert(1)"/></a></svg></body></html>`,
		"style expression":     `<html><body><p style="width: expression(alert(1))">x</p></body></html>`,
		"unquoted onerror":     `<html><body><img src=x onerror=alert(1)></body></html>`,
		"single quoted js":     `<html><body><a href='vbscript:msgbox(1)'>x</a></body></html>`,
		"data svg image":       `<html><body><img src="data:image/svg+xml;base64,PHN2ZyBvbmxvYWQ9YWxlcnQoMSk+"/></body></html>`,
		"script with slash":    `<html><body><script/src="x.js"></script></body></html>`,
		"uppercase ONCLICK":    `<html><body><p ONCLICK="alert(1)">x</p></body></html>`,
		"xlink href js":        `<html><body><svg><a xlink:href="javascript:alert(1)"><text>x</text></a></svg></body></html>`,
		"style element import": `<html><head><style>@import 'javascript:alert(1)';</style></head></html>`,
	}
	for name, body := range payloads {
		t.Run(name, func(t *testing.T) {
			p := buildTestEPUB(t, opfFor("c1.xhtml", "application/xhtml+xml"), map[string]string{"OEBPS/c1.xhtml": body})
			require.Error(t, ValidateBookFile(p, EPUB), name)
		})
	}

	// Chapter renamed to a non-content extension with a lying manifest type,
	// still referenced from the spine.
	p := buildTestEPUB(t, opfFor("c1.bin", "image/png"), map[string]string{
		"OEBPS/c1.bin": `<html><body><svg/onload=alert(1)></svg></body></html>`,
	})
	require.Error(t, ValidateBookFile(p, EPUB))

	// Benign content: escaped script prose, ongoing= attribute, normal links,
	// data: image, meta charset, stylesheet link.
	safe := buildTestEPUB(t, opfFor("c1.xhtml", "application/xhtml+xml"), map[string]string{
		"OEBPS/c1.xhtml": `<html><head><meta charset="utf-8"/><link rel="stylesheet" href="s.css"/></head><body>` +
			`<p ongoing="true">Example &lt;script&gt;alert(1)&lt;/script&gt; and the word javascript: in prose</p>` +
			`<a href="https://example.com/chapter2">next</a><a href="c1.xhtml#frag">self</a>` +
			`<img src="data:image/png;base64,iVBORw0KGgo="/></body></html>`,
	})
	require.NoError(t, ValidateBookFile(safe, EPUB))
}

// F-18/B-11: FB2 active content anywhere in the file, not just the first 4KiB.
func TestValidateFB2ScansWholeFile(t *testing.T) {
	dir := t.TempDir()
	late := `<?xml version="1.0"?><FictionBook><body><section><p>` +
		strings.Repeat("正文填充。", 2000) +
		`</p><script>alert(1)</script></section></body></FictionBook>`
	p := filepath.Join(dir, "late.fb2")
	require.NoError(t, os.WriteFile(p, []byte(late), 0o600))
	require.Error(t, ValidateBookFile(p, FB2))

	lateEvent := `<?xml version="1.0"?><FictionBook><body><section><p>` +
		strings.Repeat("x", 8192) +
		`</p><p onclick="alert(1)">y</p></section></body></FictionBook>`
	p2 := filepath.Join(dir, "late2.fb2")
	require.NoError(t, os.WriteFile(p2, []byte(lateEvent), 0o600))
	require.Error(t, ValidateBookFile(p2, FB2))

	safe := `<?xml version="1.0"?><FictionBook><body><section><p>` +
		strings.Repeat("正文。", 5000) + `</p></section></body></FictionBook>`
	p3 := filepath.Join(dir, "safe.fb2")
	require.NoError(t, os.WriteFile(p3, []byte(safe), 0o600))
	require.NoError(t, ValidateBookFile(p3, FB2))
}

// The streaming scanner must reach the same verdict no matter where chunk
// boundaries fall (tags/attributes/entities split across reads).
func TestActiveContentScannerChunkBoundaries(t *testing.T) {
	samples := []string{
		`<svg/onload=alert(1)>`,
		`<a href="&#106;avascript:alert(1)">x</a>`,
		`<p onclick = "alert(1)">x</p>`,
		`<object data="data:text/html,x"></object>`,
		`<p ongoing="true">safe &lt;script&gt;</p>`,
		`<a href="https://example.com/">safe</a>`,
		`<!-- <script>alert(1)</script> --><p>safe</p>`,
		`<style>p{color:red}</style><p>safe</p>`,
	}
	for _, s := range samples {
		want := containsActiveHTMLScript([]byte(s))
		for split := 0; split <= len(s); split++ {
			sc := newActiveContentScanner()
			sc.write([]byte(s[:split]))
			sc.write([]byte(s[split:]))
			if got := sc.active(); got != want {
				t.Fatalf("sample %q split %d: streaming=%v whole=%v", s, split, got, want)
			}
		}
		// Byte-at-a-time.
		sc := newActiveContentScanner()
		for i := range len(s) {
			sc.write([]byte{s[i]})
		}
		require.Equal(t, want, sc.active(), s)
	}
}

// F-18: ValidateAndParse returns metadata from the same pass and honours ctx.
func TestValidateAndParseEPUB(t *testing.T) {
	p := buildTestEPUB(t, opfFor("c1.xhtml", "application/xhtml+xml"), map[string]string{
		"OEBPS/c1.xhtml": `<html><body><p>hello</p></body></html>`,
	})
	m, err := ValidateAndParse(context.Background(), p, EPUB, "book.epub")
	require.NoError(t, err)
	require.Equal(t, "T", m.Title)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ValidateAndParse(ctx, p, EPUB, "book.epub")
	require.ErrorIs(t, err, context.Canceled)
}

// FBZ (zipped FB2) and CBZ SVG pages get the same active-content scan.
func TestValidateFBZAndCBZMarkupEntries(t *testing.T) {
	build := func(name string, files map[string]string) string {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for n, b := range files {
			w, err := zw.Create(n)
			require.NoError(t, err)
			_, err = w.Write([]byte(b))
			require.NoError(t, err)
		}
		require.NoError(t, zw.Close())
		p := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(p, buf.Bytes(), 0o600))
		return p
	}
	fbz := build("book.fbz", map[string]string{
		"book.fb2": `<?xml version="1.0"?><FictionBook><body><p>` + strings.Repeat("x", 8192) + `</p><script>alert(1)</script></body></FictionBook>`,
	})
	require.Error(t, ValidateBookFile(fbz, FBZ))
	cbz := build("book.cbz", map[string]string{
		"page001.svg": `<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"></svg>`,
	})
	require.Error(t, ValidateBookFile(cbz, CBZ))
	safe := build("safe.cbz", map[string]string{"page001.jpg": "jpegbytes"})
	require.NoError(t, ValidateBookFile(safe, CBZ))
}
