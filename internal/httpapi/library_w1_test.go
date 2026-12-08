package httpapi_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/proxy"
	"bookroom/internal/testutil"
)

func TestHTTPPartialMD5CollisionAndBookFields(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	prefix := bytes.Repeat([]byte("Z"), 2048)
	fileA := testutil.WriteFile(t, dir, "a.txt", append(append([]byte{}, prefix...), bytes.Repeat([]byte("1"), 952)...))
	fileB := testutil.WriteFile(t, dir, "b.txt", append(append([]byte{}, prefix...), bytes.Repeat([]byte("2"), 952)...))

	var bA api.Book
	e.expect(e.upload(e.admin, fileA), 201, &bA)
	require.NotNil(t, bA.WorkKey)
	assert.NotEmpty(t, *bA.WorkKey)
	require.NotNil(t, bA.VerifiedPartialMd5)
	assert.Equal(t, bA.Hash, *bA.VerifiedPartialMd5)

	// Same PartialMD5 but different bytes in [2048, 3000) -> 409 Conflict instead of silent 200 drop!
	var prob api.Problem
	e.expect(e.upload(e.admin, fileB), 409, &prob)
	assert.Equal(t, "/problems/conflict", prob.Type)
}

func TestHTTPListBooksSourcesStreamAndShelfIntersection(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	ep := testutil.WriteEPUB(t, dir, "santi.epub", testutil.EPUB{Title: "三体", Author: "刘慈欣"})
	var b api.Book
	e.expect(e.upload(e.admin, ep, "shelf", "科幻/硬科幻"), 201, &b)

	// sources excluding "library" returns empty BookPage{Items: [], Total: 0}.
	var emptyPage api.BookPage
	e.expect(e.call("GET", "/api/v1/books?sources=zlib,uaa", e.admin, nil), 200, &emptyPage)
	assert.Equal(t, 0, emptyPage.Total)
	assert.Empty(t, emptyPage.Items)

	// sources including "library" + stream=true returns normal JSON BookPage.
	var okPage api.BookPage
	resp := e.call("GET", "/api/v1/books?sources=zlib,library&stream=true", e.admin, nil)
	assert.Contains(t, resp.Header.Get("Content-Type"), "application/json")
	e.expect(resp, 200, &okPage)
	assert.Equal(t, 1, okPage.Total)
	require.Len(t, okPage.Items, 1)
	assert.Equal(t, b.Hash, okPage.Items[0].Hash)

	// kindId=shelf:科幻 + shelf=科幻/硬科幻 + recursive=true intersects cleanly to return the book.
	var expPage api.BookPage
	e.expect(e.call("GET", "/api/v1/explore/books?kindId="+url.QueryEscape("shelf:科幻")+"&shelf="+url.QueryEscape("科幻/硬科幻")+"&recursive=true", e.admin, nil), 200, &expPage)
	assert.Equal(t, 1, expPage.Total)
	require.Len(t, expPage.Items, 1)
	assert.Equal(t, b.Hash, expPage.Items[0].Hash)
}

func TestHTTPImportFilenameTraversalRFC5987AndEPUBScriptRejection(t *testing.T) {
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		switch r.URL.Path {
		case "/traversal":
			w.Header().Set("Content-Disposition", `attachment; filename="../../../etc/passwd.txt"`)
			_, _ = w.Write([]byte("traversal payload"))
		case "/rfc5987":
			w.Header().Set("Content-Disposition", `attachment; filename="fallback.txt"; filename*=UTF-8''%E4%B8%89%E4%BD%93%E5%90%8D.txt`)
			_, _ = w.Write([]byte("rfc5987 payload content"))
		case "/clean":
			_, _ = w.Write([]byte("clean payload content"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ext.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})

	// Traversal in upstream Content-Disposition is rejected with 400.
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url": ext.URL + "/traversal",
	}), 400, nil)

	// Traversal / path separator in request filename is rejected with 400.
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":      ext.URL + "/clean",
		"filename": "../sub/clean.txt",
	}), 400, nil)

	// RFC 5987 filename* is decoded cleanly and preferred over ASCII fallback.
	var rfcBook api.Book
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url": ext.URL + "/rfc5987",
	}), 201, &rfcBook)
	require.NotNil(t, rfcBook.OriginalFilename)
	assert.Equal(t, "三体名.txt", *rfcBook.OriginalFilename)

	// EPUB containing <script> tag is rejected with 415 Unsupported Media Type on upload.
	var epubBuf bytes.Buffer
	zw := zip.NewWriter(&epubBuf)
	add := func(name, body string) {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(body))
		require.NoError(t, err)
	}
	add("mimetype", "application/epub+zip")
	add("META-INF/container.xml", `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)
	add("OEBPS/content.opf", `<?xml version="1.0"?><package xmlns="http://www.idpf.org/opf" xmlns:dc="http://purl.org/dc/elements/1.1/" version="3.0"><metadata><dc:title>XSS</dc:title></metadata><manifest><item id="c1" href="c1.xhtml" media-type="application/xhtml+xml"/></manifest></package>`)
	add("OEBPS/c1.xhtml", `<html><body><script>alert(1)</script></body></html>`)
	require.NoError(t, zw.Close())

	xssPath := testutil.WriteFile(t, t.TempDir(), "xss.epub", epubBuf.Bytes())
	e.expect(e.upload(e.admin, xssPath), 415, nil)

	// Authorless duplicate uploads surface in /api/v1/works/duplicates.
	for i := range 2 {
		p := testutil.WriteFile(t, t.TempDir(), "无作者同书.txt", []byte(fmt.Sprintf("authorless chapter %d", i)))
		e.expect(e.upload(e.admin, p), 201, nil)
	}
	var dups api.DuplicateWorkGroupPage
	e.expect(e.call("GET", "/api/v1/works/duplicates", e.admin, nil), 200, &dups)
	assert.Equal(t, 1, dups.Total)
	require.Len(t, dups.Items, 1)
	assert.Len(t, dups.Items[0].Works, 2)
}
