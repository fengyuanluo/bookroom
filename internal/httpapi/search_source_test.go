package httpapi_test

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/proxy"
	"bookroom/internal/testutil"
)

func TestImportBookTXTMetaCoverAndDeduplication(t *testing.T) {
	pngBytes := testutil.PNG(t)
	txtBytes := []byte("第一章 陨石坠落\n\n这是正文内容。\n")
	var gotFileAuth, gotCoverAuth string

	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/books/ext-txt-1/file":
			gotFileAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="opaque_123.txt"`)
			_, _ = w.Write(txtBytes)
		case "/api/v1/books/ext-txt-1/cover":
			gotCoverAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ext.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})

	// 1. Import TXT with full external metadata & coverUrl (filename must NOT overwrite external metadata).
	var imported api.Book
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":           ext.URL + "/api/v1/books/ext-txt-1/file",
		"coverUrl":      ext.URL + "/api/v1/books/ext-txt-1/cover",
		"headers":       map[string]string{"Authorization": "Bearer ext-token"},
		"filename":      "fallback.txt",
		"format":        "TXT",
		"shelf":         "小说/科幻",
		"readingStatus": "reading",
		"metadata": map[string]any{
			"title":       "星辰变",
			"authors":     []string{"我吃西红柿"},
			"series":      "鸿蒙宇宙",
			"seriesIndex": 2,
			"description": "修真网文简介",
			"publisher":   "起点中文网",
			"published":   "2007-05-01",
			"language":    "zh",
			"tags":        []string{"修真", "玄幻"},
			"workType":    "webnovel",
			"webnovel": map[string]any{
				"wordCount":     3500000,
				"chapterCount":  680,
				"status":        "completed",
				"latestChapter": "大结局",
			},
		},
	}), 201, &imported)

	assert.Equal(t, "Bearer ext-token", gotFileAuth)
	assert.Equal(t, "Bearer ext-token", gotCoverAuth)
	assert.Len(t, imported.Hash, 32)
	assert.Equal(t, api.BookFormat("TXT"), imported.Format)
	assert.Equal(t, "星辰变", imported.Title)
	assert.Equal(t, []string{"我吃西红柿"}, imported.Authors)
	assert.Equal(t, api.WorkType("webnovel"), imported.WorkType)
	assert.True(t, imported.HasCover)
	assert.Equal(t, []string{"修真", "玄幻"}, imported.Tags)
	require.NotNil(t, imported.State.Shelf)
	assert.Equal(t, "小说/科幻", *imported.State.Shelf)
	require.NotNil(t, imported.State.ReadingStatus)
	assert.Equal(t, api.ReadingStatus("reading"), *imported.State.ReadingStatus)

	// Verify cover bytes and detailed metadata persisted in library_books.
	gotCover := e.expect(e.call("GET", "/api/v1/books/"+imported.Hash+"/cover", e.admin, nil), 200, nil)
	assert.Equal(t, pngBytes, gotCover)

	var detail struct {
		Series      string   `json:"series"`
		SeriesIndex *float64 `json:"seriesIndex"`
		Description string   `json:"description"`
		Publisher   string   `json:"publisher"`
		Published   string   `json:"published"`
		Language    string   `json:"language"`
		Webnovel    *struct {
			WordCount int64  `json:"wordCount"`
			Status    string `json:"status"`
		} `json:"webnovel"`
	}
	e.expect(e.call("GET", "/api/v1/books/"+imported.Hash, e.admin, nil), 200, &detail)
	assert.Equal(t, "鸿蒙宇宙", detail.Series)
	require.NotNil(t, detail.SeriesIndex)
	assert.Equal(t, float64(2), *detail.SeriesIndex)
	assert.Equal(t, "修真网文简介", detail.Description)
	assert.Equal(t, "起点中文网", detail.Publisher)
	assert.Equal(t, "2007-05-01", detail.Published)
	assert.Equal(t, "zh", detail.Language)
	require.NotNil(t, detail.Webnovel)
	assert.Equal(t, int64(3500000), detail.Webnovel.WordCount)
	assert.Equal(t, "completed", detail.Webnovel.Status)

	// 2. Existing book with same partialMD5: idempotent 200, protects existing/locked fields, fills empty unlocked fields.
	epubPath := testutil.WriteEPUB(t, t.TempDir(), "orig.epub", testutil.EPUB{Title: "主库原名", Author: "原作者"})
	var orig api.Book
	e.expect(e.upload(e.admin, epubPath), 201, &orig)
	// Lock title via metadata patch.
	e.expect(e.call("PATCH", "/api/v1/books/"+orig.Hash, e.admin, map[string]any{"title": "锁定书名"}), 200, nil)

	epubBytes, err := os.ReadFile(epubPath)
	require.NoError(t, err)
	ext2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/epub+zip")
		_, _ = w.Write(epubBytes)
	}))
	defer ext2.Close()

	var dup api.Book
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url": ext2.URL + "/dup.epub",
		"metadata": map[string]any{
			"title":       "外部尝试覆盖",
			"authors":     []string{"外部作者"},
			"description": "外部补空简介",
			"publisher":   "外部出版社",
		},
	}), 200, &dup)
	assert.Equal(t, orig.Hash, dup.Hash)
	assert.Equal(t, "锁定书名", dup.Title, "locked title must not be overwritten")
	assert.Equal(t, []string{"原作者"}, dup.Authors, "existing non-empty author must not be overwritten")

	var dupDetail struct {
		Description string `json:"description"`
		Publisher   string `json:"publisher"`
	}
	e.expect(e.call("GET", "/api/v1/books/"+orig.Hash, e.admin, nil), 200, &dupDetail)
	assert.Equal(t, "外部补空简介", dupDetail.Description, "empty unlocked field should be filled")
	assert.Equal(t, "外部出版社", dupDetail.Publisher, "empty unlocked field should be filled")
}

func TestImportBookTombstoneRevivalEmptyShelfAndCBR(t *testing.T) {
	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})
	_, alice := e.user("alice")

	epub1 := testutil.WriteEPUB(t, t.TempDir(), "empty_shelf.epub", testutil.EPUB{Title: "Empty Shelf Book", Author: "Author"})
	epub1Bytes, err := os.ReadFile(epub1)
	require.NoError(t, err)
	epub2 := testutil.WriteEPUB(t, t.TempDir(), "no_mat.epub", testutil.EPUB{Title: "No Materialize", Author: "Author", Salt: "nomat"})
	epub2Bytes, err := os.ReadFile(epub2)
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/b1.epub":
			w.Header().Set("Content-Type", "application/epub+zip")
			_, _ = w.Write(epub1Bytes)
		case "/b2.epub":
			w.Header().Set("Content-Type", "application/epub+zip")
			_, _ = w.Write(epub2Bytes)
		case "/comic.cbr":
			w.Header().Set("Content-Type", "application/vnd.comicbook-rar")
			_, _ = w.Write([]byte("Rar!\x1a\x07\x01\x00cbr-payload"))
		}
	}))
	defer srv.Close()

	// 1. Empty shelf + materialize=true (default) materializes Readest sync row.
	var b1 api.Book
	e.expect(e.call("POST", "/api/v1/books/import", alice, map[string]any{
		"url": srv.URL + "/b1.epub",
	}), 201, &b1)

	var pull pullResponse
	e.expect(e.call("GET", "/api/sync?since=0&type=books", alice, nil), 200, &pull)
	require.Len(t, pull.Books, 1)
	assert.Equal(t, b1.Hash, pull.Books[0].BookHash)
	assert.Nil(t, pull.Books[0].DeletedAt)

	// 2. materialize=false skips Readest books row creation.
	var b2 api.Book
	e.expect(e.call("POST", "/api/v1/books/import", alice, map[string]any{
		"url":         srv.URL + "/b2.epub",
		"materialize": false,
	}), 201, &b2)
	e.expect(e.call("GET", "/api/sync?since=0&type=books", alice, nil), 200, &pull)
	require.Len(t, pull.Books, 1, "materialize=false must not add a user sync row")

	// 3. Tombstone book via Readest sync, then re-import -> revives with strictly newer clock & refreshed metadata.
	delMs := time.Now().Add(time.Minute).UnixMilli()
	e.expect(e.call("POST", "/api/sync", alice, map[string]any{
		"books": []map[string]any{{"hash": b1.Hash, "title": b1.Title, "format": "EPUB", "deletedAt": delMs, "updatedAt": delMs}},
	}), 200, nil)
	e.expect(e.call("GET", "/api/sync?since=0&type=books", alice, nil), 200, &pull)
	require.Len(t, pull.Books, 1)
	require.NotNil(t, pull.Books[0].DeletedAt)

	// Update library metadata while tombstoned to verify revival refreshes it.
	e.expect(e.call("PATCH", "/api/v1/books/"+b1.Hash, e.admin, map[string]any{"title": "Revived Title"}), 200, nil)

	// Re-import using expectedHash fast-path (no network needed) with new shelf.
	var revived api.Book
	e.expect(e.call("POST", "/api/v1/books/import", alice, map[string]any{
		"url":          "http://127.0.0.1:1/should-not-be-fetched",
		"expectedHash": b1.Hash,
		"shelf":        "重温",
	}), 200, &revived)
	require.NotNil(t, revived.State.Shelf)
	assert.Equal(t, "重温", *revived.State.Shelf)
	assert.Equal(t, "Revived Title", revived.Title)

	e.expect(e.call("GET", "/api/sync?since=0&type=books", alice, nil), 200, &pull)
	require.Len(t, pull.Books, 1)
	assert.Nil(t, pull.Books[0].DeletedAt, "tombstone must be cleared after revival")
	assert.Equal(t, "Revived Title", pull.Books[0].Title)

	// 4. Admin deletes book (tombstones user row), then re-ingesting via UploadBook with shelf also revives tombstone!
	e.expect(e.call("DELETE", "/api/v1/books/"+b1.Hash, e.admin, nil), 204, nil)
	e.expect(e.call("GET", "/api/sync?since=0&type=books", alice, nil), 200, &pull)
	require.NotNil(t, pull.Books[0].DeletedAt)

	e.expect(e.upload(alice, epub1, "shelf", "复活书单"), 201, nil)
	e.expect(e.call("GET", "/api/sync?since=0&type=books", alice, nil), 200, &pull)
	assert.Nil(t, pull.Books[0].DeletedAt, "ingest with opts.Shelf must revive prior tombstone")

	// 5. CBR boundary: imports to library_books (201), but never materializes Readest sync row.
	var cbr api.Book
	e.expect(e.call("POST", "/api/v1/books/import", alice, map[string]any{
		"url":   srv.URL + "/comic.cbr",
		"shelf": "漫画",
	}), 201, &cbr)
	assert.Equal(t, api.BookFormat("CBR"), cbr.Format)
	assert.Nil(t, cbr.State.Shelf)
	e.expect(e.call("GET", "/api/sync?since=0&type=books", alice, nil), 200, &pull)
	for _, row := range pull.Books {
		assert.NotEqual(t, cbr.Hash, row.BookHash, "CBR must never appear in Readest books")
	}
}

func TestImportBookValidationSSRFRedirectsAndSingleflight(t *testing.T) {
	// Invalid EPUB zip without META-INF/container.xml
	var badZip bytes.Buffer
	zw := zip.NewWriter(&badZip)
	w, _ := zw.Create("hello.txt")
	_, _ = w.Write([]byte("not an epub"))
	_ = zw.Close()

	validEPUBPath := testutil.WriteEPUB(t, t.TempDir(), "sf.epub", testutil.EPUB{Title: "Singleflight Book", Author: "SF"})
	validEPUB, err := os.ReadFile(validEPUBPath)
	require.NoError(t, err)

	var sfHits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cross-origin redirect MUST strip Authorization.
		assert.Empty(t, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/epub+zip")
		_, _ = w.Write(validEPUB)
	}))
	defer cdn.Close()

	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html-ct.epub":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html><body>login required</body></html>"))
		case "/html-body.epub":
			w.Header().Set("Content-Type", "application/epub+zip")
			_, _ = w.Write([]byte("<!DOCTYPE html><html><body>error</body></html>"))
		case "/bad-zip.epub":
			w.Header().Set("Content-Type", "application/epub+zip")
			_, _ = w.Write(badZip.Bytes())
		case "/bad.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("not a pdf file"))
		case "/not-found.epub":
			w.WriteHeader(http.StatusNotFound)
		case "/bad-gateway.epub":
			w.WriteHeader(http.StatusInternalServerError)
		case "/slow.txt":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("chunk1"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(250 * time.Millisecond)
		case "/too-big.txt":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(bytes.Repeat([]byte("A"), 2048))
		case "/redir.epub":
			http.Redirect(w, r, cdn.URL+"/books/sf.epub", http.StatusFound)
		case "/sf.epub":
			sfHits.Add(1)
			time.Sleep(120 * time.Millisecond)
			w.Header().Set("Content-Type", "application/epub+zip")
			_, _ = w.Write(validEPUB)
		}
	}))
	defer ext.Close()

	// 1. Untrusted proxy blocks loopback with 422 /problems/ssrf-blocked.
	eUntrusted := newEnv(t)
	var prob struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
	}
	resp := eUntrusted.call("POST", "/api/v1/books/import", eUntrusted.admin, map[string]any{"url": ext.URL + "/sf.epub"})
	assert.Equal(t, "application/problem+json", strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	eUntrusted.expect(resp, 422, &prob)
	assert.Equal(t, "/problems/ssrf-blocked", prob.Type)

	// 2. Trusted proxy tests format validation, 502, 504, 413, 302 auth stripping, and singleflight.
	px := proxy.NewForTest(false, []string{"127.0.0.1"})
	px.IdleTimeout = 60 * time.Millisecond
	e := newEnv(t, envOptions{proxy: px})

	for _, p := range []string{"/html-ct.epub", "/html-body.epub", "/bad-zip.epub", "/bad.pdf"} {
		e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{"url": ext.URL + p}), 415, nil)
	}

	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{"url": ext.URL + "/not-found.epub"}), 404, &prob)
	assert.Equal(t, "/problems/not-found", prob.Type)

	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{"url": ext.URL + "/bad-gateway.epub"}), 502, &prob)
	assert.Equal(t, "/problems/upstream", prob.Type)

	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{"url": ext.URL + "/slow.txt"}), 504, &prob)
	assert.Equal(t, "/problems/upstream-timeout", prob.Type)

	// Shrink MaxUpload temporarily to test 413.
	origMax := e.deps.Cfg.MaxUpload
	e.deps.Cfg.MaxUpload = 1024
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{"url": ext.URL + "/too-big.txt"}), 413, nil)
	e.deps.Cfg.MaxUpload = origMax

	// 302 cross-origin redirect strips Authorization and ingests cleanly.
	var redirBook api.Book
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":     ext.URL + "/redir.epub",
		"headers": map[string]string{"Authorization": "Bearer secret-src-tok"},
	}), 201, &redirBook)
	assert.Equal(t, "Singleflight Book", redirBook.Title)

	// Remove book so singleflight test does a fresh download.
	e.expect(e.call("DELETE", "/api/v1/books/"+redirBook.Hash, e.admin, nil), 204, nil)
	_, alice := e.user("alice")

	// Singleflight: two concurrent callers for the same URL coalesce to 1 upstream fetch and materialize independently.
	px.IdleTimeout = 5 * time.Second
	var wg sync.WaitGroup
	statuses := make([]int, 2)
	wg.Add(2)
	for i, tc := range []struct {
		tok   string
		shelf string
	}{
		{e.admin, "AdminShelf"},
		{alice, "AliceShelf"},
	} {
		go func(idx int, token, shelf string) {
			defer wg.Done()
			r := e.call("POST", "/api/v1/books/import", token, map[string]any{
				"url":   ext.URL + "/sf.epub",
				"shelf": shelf,
			})
			defer r.Body.Close()
			statuses[idx] = r.StatusCode
		}(i, tc.tok, tc.shelf)
	}
	wg.Wait()
	assert.Equal(t, int32(1), sfHits.Load(), "concurrent imports of the same URL must coalesce via singleflight")
	assert.ElementsMatch(t, []int{201, 200}, statuses)

	var adminBook, aliceBook api.Book
	e.expect(e.call("GET", "/api/v1/books/"+redirBook.Hash, e.admin, nil), 200, &adminBook)
	e.expect(e.call("GET", "/api/v1/books/"+redirBook.Hash, alice, nil), 200, &aliceBook)
	require.NotNil(t, adminBook.State.Shelf)
	require.NotNil(t, aliceBook.State.Shelf)
	assert.Equal(t, "AdminShelf", *adminBook.State.Shelf)
	assert.Equal(t, "AliceShelf", *aliceBook.State.Shelf)
}

func TestUploadBookWithMetadataAndCoverParts(t *testing.T) {
	e := newEnv(t)
	txtPath := testutil.WriteFile(t, t.TempDir(), "raw_upload_999.txt", []byte("降级上传正文"))
	pngBytes := testutil.PNG(t)

	// Deliberately put `file` part FIRST before `metadata`, `cover`, and `shelf`!
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filepath.Base(txtPath))
	require.NoError(t, err)
	raw, err := os.ReadFile(txtPath)
	require.NoError(t, err)
	_, _ = fw.Write(raw)

	metaJSON, _ := json.Marshal(map[string]any{
		"title":       "降级保留书名",
		"authors":     []string{"降级作者"},
		"description": "降级简介",
		"tags":        []string{"降级标签"},
		"workType":    "webnovel",
		"webnovel":    map[string]any{"wordCount": 12345, "status": "ongoing"},
	})
	require.NoError(t, mw.WriteField("metadata", string(metaJSON)))
	cw, err := mw.CreateFormFile("cover", "cover.png")
	require.NoError(t, err)
	_, _ = cw.Write(pngBytes)
	require.NoError(t, mw.WriteField("shelf", "降级书单"))
	require.NoError(t, mw.Close())

	req, err := http.NewRequest("POST", e.srv.URL+"/api/v1/books", &buf)
	require.NoError(t, err)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+e.admin)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	var b api.Book
	e.expect(resp, 201, &b)
	assert.Equal(t, "降级保留书名", b.Title)
	assert.Equal(t, []string{"降级作者"}, b.Authors)
	assert.Equal(t, []string{"降级标签"}, b.Tags)
	assert.Equal(t, api.WorkType("webnovel"), b.WorkType)
	assert.True(t, b.HasCover)
	require.NotNil(t, b.State.Shelf)
	assert.Equal(t, "降级书单", *b.State.Shelf)

	gotCover := e.expect(e.call("GET", "/api/v1/books/"+b.Hash+"/cover", e.admin, nil), 200, nil)
	assert.Equal(t, pngBytes, gotCover)
}

func TestProxySearchSourceAndSearchSourceReplica(t *testing.T) {
	payload := []byte("0123456789ABCDEF")
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/login":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"accessToken":"ext-tok","refreshToken":"ext-ref"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/books":
			if r.Header.Get("Authorization") == "Bearer expired" {
				w.Header().Set("Set-Cookie", "sid=bad")
				w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"error":"invalid token"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"items":[{"hash":"ext-1","format":"EPUB","size":16,"title":"三体","authors":["刘慈欣"],"tags":[],"workType":"published","hasCover":false,"lockedFields":[],"addedAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z","state":{},"source":{"id":"s1","name":"源1"}}],"total":1}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/books/ext-1/sources":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"items":[{"id":"alt-1","sourceId":"s2","sourceName":"源2","format":"EPUB","size":2048,"quality":"精校"}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/books/ext-1/file":
			if rng := r.Header.Get("Range"); rng == "bytes=0-3" {
				w.Header().Set("Content-Type", "application/epub+zip")
				w.Header().Set("Content-Range", "bytes 0-3/16")
				w.Header().Set("Accept-Ranges", "bytes")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[:4])
				return
			}
			w.Header().Set("Content-Type", "application/epub+zip")
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ext.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})

	// 1. Login via search-source proxy.
	var loginRes map[string]any
	resp := e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": ext.URL,
		"path":      "/api/v1/auth/login",
		"method":    "POST",
		"body":      map[string]string{"username": "u", "password": "p"},
	})
	assert.Equal(t, "200", resp.Header.Get("X-Proxy-Upstream-Status"))
	e.expect(resp, 200, &loginRes)
	assert.Equal(t, "ext-tok", loginRes["accessToken"])

	// 2. Search returns Book with optional source label.
	var searchRes struct {
		Items []struct {
			Hash   string `json:"hash"`
			Source *struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"source"`
		} `json:"items"`
	}
	e.expect(e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": ext.URL,
		"path":      "/api/v1/books?q=三体",
		"method":    "GET",
	}), 200, &searchRes)
	require.Len(t, searchRes.Items, 1)
	require.NotNil(t, searchRes.Items[0].Source)
	assert.Equal(t, "s1", searchRes.Items[0].Source.ID)

	// 3. /sources endpoint allowed.
	var sourcesRes struct {
		Items []struct {
			ID         string `json:"id"`
			SourceName string `json:"sourceName"`
		} `json:"items"`
	}
	e.expect(e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": ext.URL,
		"path":      "/api/v1/books/ext-1/sources",
		"method":    "GET",
	}), 200, &sourcesRes)
	require.Len(t, sourcesRes.Items, 1)
	assert.Equal(t, "alt-1", sourcesRes.Items[0].ID)

	// 4. Range 206 streaming file pass-through.
	rangeResp := e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": ext.URL,
		"path":      "/api/v1/books/ext-1/file",
		"method":    "GET",
		"headers":   map[string]string{"Range": "bytes=0-3"},
	})
	assert.Equal(t, "206", rangeResp.Header.Get("X-Proxy-Upstream-Status"))
	assert.Equal(t, "bytes 0-3/16", rangeResp.Header.Get("Content-Range"))
	gotSlice := e.expect(rangeResp, 206, nil)
	assert.Equal(t, []byte("0123"), gotSlice)

	// 5. Upstream 401 is preserved (NOT rewritten to 403), strips Set-Cookie/WWW-Authenticate, sets X-Proxy-Upstream-Status,
	//    and CORS exposes X-Proxy-Upstream-Status.
	unauthResp := e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": ext.URL,
		"path":      "/api/v1/books",
		"method":    "GET",
		"headers":   map[string]string{"Authorization": "Bearer expired"},
	}, "Origin", "https://reader.example.com")
	assert.Equal(t, "401", unauthResp.Header.Get("X-Proxy-Upstream-Status"))
	assert.Empty(t, unauthResp.Header.Get("Set-Cookie"))
	assert.Empty(t, unauthResp.Header.Get("Www-Authenticate"))
	assert.Contains(t, unauthResp.Header.Get("Access-Control-Expose-Headers"), "X-Proxy-Upstream-Status")
	e.expect(unauthResp, 401, nil)

	// 6. Disallowed path is rejected with 400.
	e.expect(e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": ext.URL,
		"path":      "/api/v1/books/../users",
		"method":    "GET",
	}), 400, nil)

	// 7. search_source replica push & pull works end-to-end.
	var me struct{ ID string }
	e.expect(e.call("GET", "/api/v1/me", e.admin, nil), 200, &me)
	hlc := fmt.Sprintf("%013x-00000001-dev1", time.Now().UnixMilli())
	e.expect(e.call("POST", "/api/sync/replicas", e.admin, map[string]any{
		"rows": []map[string]any{
			{
				"user_id":        me.ID,
				"kind":           "search_source",
				"replica_id":     "src-1",
				"schema_version": 1,
				"updated_at_ts":  hlc,
				"fields_jsonb": map[string]any{
					"name":    map[string]any{"v": "My Source", "t": hlc, "s": "dev1"},
					"url":     map[string]any{"v": ext.URL, "t": hlc, "s": "dev1"},
					"enabled": map[string]any{"v": true, "t": hlc, "s": "dev1"},
				},
			},
		},
	}), 200, nil)

	var repPull struct {
		Rows []struct {
			Kind      string `json:"kind"`
			ReplicaID string `json:"replica_id"`
		} `json:"rows"`
	}
	e.expect(e.call("GET", "/api/sync/replicas?kind=search_source", e.admin, nil), 200, &repPull)
	require.Equal(t, 1, len(repPull.Rows))
	assert.Equal(t, "search_source", repPull.Rows[0].Kind)
	assert.Equal(t, "src-1", repPull.Rows[0].ReplicaID)
}

func TestStreamingNDJSONFlushCBZMIMEAndTruncationAbort(t *testing.T) {
	firstFrameRead := make(chan struct{})
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/books":
			w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"type":"start","protocolVersion":1}` + "\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-firstFrameRead:
			case <-time.After(3 * time.Second):
			}
			_, _ = w.Write([]byte(`{"type":"done","totalItems":0}` + "\n"))
		case "/api/v1/books/cbz-1/file":
			w.Header().Set("Content-Type", "application/vnd.comicbook+zip")
			_, _ = w.Write([]byte("PK-cbz"))
		case "/api/v1/books/trunc-1/file":
			w.Header().Set("Content-Type", "application/epub+zip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("A"), 8192))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(250 * time.Millisecond)
		}
	}))
	defer ext.Close()

	px := proxy.NewForTest(false, []string{"127.0.0.1"})
	px.IdleTimeout = 60 * time.Millisecond
	e := newEnv(t, envOptions{proxy: px})

	// 1. Streaming NDJSON flushes first line immediately before upstream closes.
	streamResp := e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": ext.URL,
		"path":      "/api/v1/books?q=test&stream=1",
		"method":    "GET",
	})
	defer streamResp.Body.Close()
	require.Equal(t, 200, streamResp.StatusCode)
	assert.Equal(t, "no", streamResp.Header.Get("X-Accel-Buffering"))
	assert.Equal(t, "no-store, no-transform", streamResp.Header.Get("Cache-Control"))
	assert.Empty(t, streamResp.Header.Get("Content-Length"))

	br := bufio.NewReader(streamResp.Body)
	line1, err := br.ReadString('\n')
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"start","protocolVersion":1}`, line1)
	close(firstFrameRead)
	line2, err := br.ReadString('\n')
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"done","totalItems":0}`, line2)
	streamResp.Body.Close()

	// 2. CBZ safeMIME preservation.
	cbzResp := e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": ext.URL,
		"path":      "/api/v1/books/cbz-1/file",
		"method":    "GET",
	})
	assert.Equal(t, "application/vnd.comicbook+zip", cbzResp.Header.Get("Content-Type"))
	assert.Equal(t, []byte("PK-cbz"), e.expect(cbzResp, 200, nil))

	// 3. Truncation guard: upstream read error after WriteHeader aborts stream instead of clean EOF.
	truncResp := e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
		"serverUrl": ext.URL,
		"path":      "/api/v1/books/trunc-1/file",
		"method":    "GET",
	})
	defer truncResp.Body.Close()
	require.Equal(t, 200, truncResp.StatusCode)
	_, readErr := io.ReadAll(truncResp.Body)
	assert.Error(t, readErr, "truncated upstream body must abort downstream read rather than emitting clean EOF")
}

func TestImportBookErrorPropagationTXTValidationAndAuthScopedSingleflight(t *testing.T) {
	var authHits atomic.Int32
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/conflict":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"detail":"export conflict"}`)
		case "/rate-limited":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":"quota exceeded"}`)
		case "/ws.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprint(w, "   \r\n\t  ")
		case "/cf.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprint(w, "<!DOCTYPE html><html><head><title>Just a moment...</title></head><body>/cdn-cgi/challenge-platform</body></html>")
		case "/auth-book.txt":
			authHits.Add(1)
			time.Sleep(100 * time.Millisecond)
			if r.Header.Get("Authorization") != "Bearer good" {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"detail":"wrong token"}`)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprint(w, "第一章 正文内容。")
		}
	}))
	defer ext.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})

	// 1. Non-fallback 409 & 429 propagation (with Retry-After).
	var prob struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{"url": ext.URL + "/conflict"}), 409, &prob)
	assert.Equal(t, "/problems/conflict", prob.Type)
	assert.Equal(t, "export conflict", prob.Detail)

	rlResp := e.call("POST", "/api/v1/books/import", e.admin, map[string]any{"url": ext.URL + "/rate-limited"})
	assert.Equal(t, "30", rlResp.Header.Get("Retry-After"))
	e.expect(rlResp, 429, &prob)
	assert.Equal(t, "/problems/rate-limited", prob.Type)
	assert.Equal(t, "quota exceeded", prob.Detail)

	// 2. TXT rejects whitespace-only and Cloudflare HTML interstitials with 415.
	for _, p := range []string{"/ws.txt", "/cf.txt"} {
		e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{"url": ext.URL + p}), 415, nil)
	}

	// 3. Auth-scoped singleflight: different auth headers do NOT coalesce.
	var wg sync.WaitGroup
	statuses := make([]int, 2)
	wg.Add(2)
	for i, hdr := range []string{"Bearer bad", "Bearer good"} {
		go func(idx int, authHdr string) {
			defer wg.Done()
			r := e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
				"url":     ext.URL + "/auth-book.txt",
				"headers": map[string]string{"Authorization": authHdr},
			})
			defer r.Body.Close()
			statuses[idx] = r.StatusCode
		}(i, hdr)
	}
	wg.Wait()
	assert.Equal(t, int32(2), authHits.Load(), "different auth headers must not coalesce")
	assert.Equal(t, []int{409, 201}, statuses)
}
