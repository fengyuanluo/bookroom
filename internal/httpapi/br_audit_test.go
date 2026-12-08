package httpapi_test

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"bookroom/internal/library"
	"bookroom/internal/proxy"
	"bookroom/internal/scrape"
	"bookroom/internal/testutil"
)

type stubHTTPProvider struct {
	id       string
	workType api.WorkType
	search   func(context.Context, scrape.Query) ([]scrape.Candidate, error)
	get      func(context.Context, string) (scrape.Candidate, error)
}

func (p *stubHTTPProvider) ID() string              { return p.id }
func (p *stubHTTPProvider) Name() string            { return p.id }
func (p *stubHTTPProvider) WorkType() api.WorkType  { return p.workType }
func (p *stubHTTPProvider) Enabled() (bool, string) { return true, "" }
func (p *stubHTTPProvider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	return p.search(ctx, q)
}
func (p *stubHTTPProvider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	return p.get(ctx, id)
}

func TestHTTPMiddlewareDoubleSlashCanonicalization(t *testing.T) {
	e := newEnv(t)

	// BR-1: OpenAPI validator validates //api/v1/users instead of skipping on prefix mismatch.
	e.expect(e.call("POST", "//api/v1/users", e.admin, map[string]any{}), 400, nil)

	// BR-1: Error rendering uses canonical path for OPDS (401 + WWW-Authenticate) and Readest (403 JSON).
	req, err := http.NewRequest("GET", e.srv.URL+"//opds", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("WWW-Authenticate"), "Basic")

	var rErr struct {
		Error string `json:"error"`
	}
	e.expect(e.call("GET", "/api//sync?since=0", "", nil), 403, &rErr)
	assert.Equal(t, "Not authenticated", rErr.Error)

	// BR-1: NoRoute web fallback refuses SPA HTML for non-existent //opds/missing.
	web := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(web, "index.html"), []byte("<html>spa</html>"), 0o644))
	e.deps.Cfg.WebDir = web
	webSrv := newServer(t, e)
	resp, err = http.Get(webSrv + "//opds/missing")
	require.NoError(t, err)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.NotContains(t, string(raw), "<html>spa</html>")

	// BR-1: Multipart upload to //api/v1/books routes cleanly with validator bypass intact.
	ep := testutil.WriteEPUB(t, t.TempDir(), "clean.epub", testutil.EPUB{Title: "CleanPath", Author: "A"})
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "clean.epub")
	require.NoError(t, err)
	data, err := os.ReadFile(ep)
	require.NoError(t, err)
	_, _ = fw.Write(data)
	require.NoError(t, mw.Close())
	upReq, err := http.NewRequest("POST", e.srv.URL+"//api/v1/books", &buf)
	require.NoError(t, err)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("Authorization", "Bearer "+e.admin)
	upResp, err := http.DefaultClient.Do(upReq)
	require.NoError(t, err)
	var b book
	e.expect(upResp, 201, &b)
	assert.Equal(t, "CleanPath", b.Title)
}

func TestImportBookAuthScopeCoverRaceAndRefresh409(t *testing.T) {
	dir := t.TempDir()
	covA := append(testutil.PNG(t), make([]byte, 1200)...)
	covA = append(covA, []byte("COVER-A")...)
	covB := append(testutil.PNG(t), make([]byte, 1200)...)
	covB = append(covB, []byte("COVER-B")...)
	epA := testutil.WriteEPUB(t, dir, "a.epub", testutil.EPUB{Title: "BookA", Author: "AuthA"})
	epB := testutil.WriteEPUB(t, dir, "b.epub", testutil.EPUB{Title: "BookB", Author: "AuthB"})
	epANoCov := testutil.WriteEPUB(t, dir, "acov.epub", testutil.EPUB{Title: "NoCov", Author: "Auth", ISBN: "9780765382030"})
	bytesA, _ := os.ReadFile(epA)
	bytesB, _ := os.ReadFile(epB)
	bytesNoCov, _ := os.ReadFile(epANoCov)

	var upHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/book-auth":
			upHits.Add(1)
			time.Sleep(30 * time.Millisecond) // overlap concurrent imports on same URL
			w.Header().Set("Content-Type", "application/epub+zip")
			if r.Header.Get("X-Custom-Auth") == "secret-B" {
				_, _ = w.Write(bytesB)
				return
			}
			_, _ = w.Write(bytesA)
		case "/book-nocov":
			w.Header().Set("Content-Type", "application/epub+zip")
			_, _ = w.Write(bytesNoCov)
		case "/cover-explicit.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(covA)
		case "/cover-scraper.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(covB)
		}
	}))
	defer srv.Close()

	// Scraper tries to set cover-scraper.png on matching ISBN, racing explicit coverUrl (/cover-explicit.png).
	prov := &stubHTTPProvider{
		id: "raceprov", workType: api.WorkTypePublished,
		search: func(context.Context, scrape.Query) ([]scrape.Candidate, error) {
			return []scrape.Candidate{{Provider: "raceprov", ProviderID: "r1", Metadata: library.Metadata{Title: "NoCov", ISBN: "9780765382030"}}}, nil
		},
		get: func(context.Context, string) (scrape.Candidate, error) {
			return scrape.Candidate{
				Provider: "raceprov", ProviderID: "r1",
				CoverURL: srv.URL + "/cover-scraper.png",
				Metadata: library.Metadata{Title: "NoCov", ISBN: "9780765382030", Description: "Scraped desc"},
			}, nil
		},
	}

	e := newEnv(t, envOptions{
		providers: []scrape.Provider{prov},
		proxy:     proxy.NewForTest(false, []string{"127.0.0.1"}),
	})
	e.scrape.SetCoverHTTPClient(srv.Client())

	// BR-5: Concurrent imports to same URL with different unlisted auth headers do NOT share singleflight cache.
	_, userB := e.user("bob")
	var wg sync.WaitGroup
	var bookA, bookB book
	wg.Add(2)
	go func() {
		defer wg.Done()
		resp := e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
			"url":     srv.URL + "/book-auth",
			"headers": map[string]string{"X-Custom-Auth": "secret-A"},
		})
		e.expect(resp, 201, &bookA)
	}()
	go func() {
		defer wg.Done()
		resp := e.call("POST", "/api/v1/books/import", userB, map[string]any{
			"url":     srv.URL + "/book-auth",
			"headers": map[string]string{"X-Custom-Auth": "secret-B"},
		})
		e.expect(resp, 201, &bookB)
	}()
	wg.Wait()
	assert.Equal(t, int32(2), upHits.Load(), "distinct custom auth header scopes must bypass shared singleflight")
	assert.Equal(t, "BookA", bookA.Title)
	assert.Equal(t, "BookB", bookB.Title)
	assert.NotEqual(t, bookA.Hash, bookB.Hash)

	// BR-6: Fresh import with explicit coverUrl seeds cover before scraper runs, beating /cover-scraper.png.
	var imported book
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":      srv.URL + "/book-nocov",
		"coverUrl": srv.URL + "/cover-explicit.png",
	}), 201, &imported)
	assert.True(t, imported.HasCover)

	// Wait briefly for background scraper and verify explicit cover was NOT overwritten.
	require.Eventually(t, func() bool {
		var cur book
		e.expect(e.call("GET", "/api/v1/books/"+imported.Hash, e.admin, nil), 200, &cur)
		return cur.Description == "Scraped desc"
	}, 2*time.Second, 20*time.Millisecond)
	covResp := e.call("GET", "/api/v1/books/"+imported.Hash+"/cover", e.admin, nil)
	gotCov := e.expect(covResp, 200, nil)
	assert.Equal(t, covA, gotCov, "explicit coverUrl must survive background auto-scrape")

	// BR-6: expectedHash fast-path backfills coverUrl when book lacks cover.
	epFast := testutil.WriteEPUB(t, dir, "fast.epub", testutil.EPUB{Title: "FastNoCov", Author: "A"})
	var fast book
	e.expect(e.upload(e.admin, epFast), 201, &fast)
	assert.False(t, fast.HasCover)
	var fastAfter book
	e.expect(e.call("POST", "/api/v1/books/import", userB, map[string]any{
		"url":      srv.URL + "/book-nocov",
		"hash":     fast.Hash,
		"coverUrl": srv.URL + "/cover-explicit.png",
	}), 200, &fastAfter)
	assert.True(t, fastAfter.HasCover, "expectedHash fast-path must download coverUrl when !hasCover")

	// BR-23: RefreshBookMetadata returns 409 when ScrapeAuto is disabled.
	e.deps.Cfg.ScrapeAuto = false
	e.expect(e.call("POST", "/api/v1/books/"+fast.Hash+"/metadata/refresh", e.admin, nil), 409, nil)
}

func TestExploreParamsANDLimitWorkTypeAndPageBounds(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	ep1 := testutil.WriteEPUB(t, dir, "sub.epub", testutil.EPUB{Title: "SubShelf", Author: "A", Subjects: []string{"SciFi", "Space"}})
	ep2 := testutil.WriteEPUB(t, dir, "one.epub", testutil.EPUB{Title: "OneTag", Author: "B", Subjects: []string{"SciFi"}})
	var b1, b2 book
	e.expect(e.upload(e.admin, ep1, "shelf", "小说/仙侠"), 201, &b1)
	e.expect(e.upload(e.admin, ep2, "shelf", "历史"), 201, &b2)
	e.expect(e.call("PUT", "/api/v1/books/"+b1.Hash+"/state", e.admin, map[string]any{"readingStatus": "reading"}), 200, nil)

	// BR-8: kindId=shelf:小说 + identical shelf=小说 preserves Recursive=true and finds 小说/仙侠.
	var page struct {
		Items []book `json:"items"`
		Total int    `json:"total"`
	}
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&kindId="+url.QueryEscape("shelf:小说")+"&shelf="+url.QueryEscape("小说"), e.admin, nil), 200, &page)
	assert.Equal(t, 1, page.Total)
	assert.Equal(t, b1.Hash, page.Items[0].Hash)

	// BR-8: kindId=tag:SciFi + tag=Space AND-combines tags (only b1 matches).
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&kindId=tag:SciFi&tag=Space", e.admin, nil), 200, &page)
	assert.Equal(t, 1, page.Total)
	assert.Equal(t, b1.Hash, page.Items[0].Hash)

	// BR-8: contradictory status filters yield empty intersection (Total: 0) rather than overriding kindId.
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&kindId=status:reading&status=finished", e.admin, nil), 200, &page)
	assert.Equal(t, 0, page.Total)

	// BR-12: limit=500 allowed, limit=501 rejected 400; workType=comic and document accepted.
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&limit=500", e.admin, nil), 200, &page)
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&limit=501", e.admin, nil), 400, nil)
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&workType=comic", e.admin, nil), 200, &page)
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&workType=document", e.admin, nil), 200, &page)

	// BR-24c: page > 1_000_000 returns 400.
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&page=1000001", e.admin, nil), 400, nil)
}

func TestStatsSanitizationAndKosyncSameMsAndSkewE2E(t *testing.T) {
	e := newEnv(t)

	// BR-10: Negative / oversized statPages ignored on push, valid event counted; >20y stats range rejected 400.
	nowSec := float64(time.Now().Unix())
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"statBooks": []map[string]any{{"book_hash": "bstat", "title": "StatsBook", "authors": "A"}},
		"statPages": []map[string]any{
			{"book_hash": "bstat", "page": -1, "start_time": nowSec, "duration": 100},
			{"book_hash": "bstat", "page": 1, "start_time": nowSec, "duration": -50},
			{"book_hash": "bstat", "page": 2, "start_time": nowSec, "duration": 86400*365 + 5},
			{"book_hash": "bstat", "page": 3, "start_time": nowSec, "duration": 42, "total_pages": 100},
		},
	}), 200, nil)
	var sum struct {
		TotalSeconds int64 `json:"totalSeconds"`
		TotalPages   int64 `json:"totalPages"`
	}
	e.expect(e.call("GET", "/api/v1/stats/summary", e.admin, nil), 200, &sum)
	assert.Equal(t, int64(42), sum.TotalSeconds)
	assert.Equal(t, int64(1), sum.TotalPages)
	e.expect(e.call("GET", "/api/v1/stats/daily?from=2000-01-01&to=2025-01-01", e.admin, nil), 400, nil)

	// BR-11: Setup KOSync device and upload a book.
	ep := testutil.WriteEPUB(t, t.TempDir(), "ks.epub", testutil.EPUB{Title: "KS", Author: "A"})
	var b book
	e.expect(e.upload(e.admin, ep), 201, &b)
	var dev struct {
		Key            string
		KosyncUsername string
	}
	e.expect(e.call("POST", "/api/v1/devices", e.admin, map[string]string{"name": "KR"}), 201, &dev)
	kh := []string{"x-auth-user", dev.KosyncUsername, "x-auth-key", md5hex(dev.Key)}

	// Two consecutive immediate PUTs (may hit same ms) must both mirror to Readest.
	const xp1 = "/body/DocFragment[1]/body/p[1]/text().1"
	const xp2 = "/body/DocFragment[1]/body/p[2]/text().2"
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{"document": b.Hash, "progress": xp1, "percentage": 0.1, "device": "KR"}, kh...), 200, nil)
	e.expect(e.call("PUT", "/kosync/syncs/progress", "", map[string]any{"document": b.Hash, "progress": xp2, "percentage": 0.2, "device": "KR"}, kh...), 200, nil)
	var pull pullResponse
	e.expect(e.call("GET", "/api/sync?since=0&type=configs", e.admin, nil), 200, &pull)
	require.Len(t, pull.Configs, 1)
	assert.Equal(t, xp2, *pull.Configs[0].Xpointer)

	// Extreme skewed Readest updatedAt (+10y) is clamped to ~+60s on push.
	tenYearsLater := float64(time.Now().Add(10 * 365 * 24 * time.Hour).UnixMilli())
	e.expect(e.call("POST", "/api/sync", e.admin, map[string]any{
		"configs": []map[string]any{{"bookHash": b.Hash, "xpointer": "/body/DocFragment[2]/body/p[1]/text().0", "updatedAt": tenYearsLater}},
	}), 200, nil)
	var fullPull api.ReadestPullResponse
	e.expect(e.call("GET", "/api/sync?since=0&type=configs", e.admin, nil), 200, &fullPull)
	require.Len(t, fullPull.Configs, 1)
	require.NotNil(t, fullPull.Configs[0].UpdatedAt)
	parsedAt, err := time.Parse(time.RFC3339Nano, *fullPull.Configs[0].UpdatedAt)
	require.NoError(t, err)
	assert.Less(t, time.Until(parsedAt), 90*time.Second, "10y skewed Readest timestamp must be clamped near now+60s")
}

func TestOPDSComplianceBR16BR17AndBR24(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = fmt.Fprintf(w, `<feed><title>%s</title></feed>`, r.URL.RawQuery)
		case "/big":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, strings.Repeat("x", 300))
		}
	}))
	defer upstream.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})

	// Seed a shelf hierarchy Cat -> Cat/Sub with 0 direct books in Cat and 1 in Cat/Sub, plus a tag "Sci Fi".
	ep := testutil.WriteEPUB(t, t.TempDir(), "sub.epub", testutil.EPUB{Title: "CatBook", Author: "A", Subjects: []string{"Sci Fi"}})
	var b book
	e.expect(e.upload(e.admin, ep, "shelf", "Cat/Sub"), 201, &b)
	e.expect(e.call("PUT", "/api/v1/books/"+b.Hash+"/state", e.admin, map[string]any{"readingStatus": "reading"}), 200, nil)

	opdsGet := func(path string) (int, string, []byte) {
		req, err := http.NewRequest("GET", e.srv.URL+path, nil)
		require.NoError(t, err)
		req.SetBasicAuth("admin", "adminpass")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), raw
	}

	// BR-24a: Non-root parent shelf with 0 direct books and sub-shelves serves Navigation feed without opensearch:totalResults.
	code, ct, catBody := opdsGet("/opds/shelves?path=Cat")
	assert.Equal(t, 200, code)
	assert.Contains(t, ct, "kind=navigation")
	assert.NotContains(t, string(catBody), "opensearch:totalResults")

	// Leaf shelf Cat/Sub has rel="up" pointing to Cat with Navigation type matching Cat's actual feed type.
	code, _, subBody := opdsGet("/opds/shelves?path=" + url.QueryEscape("Cat/Sub"))
	assert.Equal(t, 200, code)
	var subFeed struct {
		Links []struct {
			Rel  string `xml:"rel,attr"`
			Href string `xml:"href,attr"`
			Type string `xml:"type,attr"`
		} `xml:"link"`
	}
	require.NoError(t, xml.Unmarshal(subBody, &subFeed))
	for _, l := range subFeed.Links {
		if l.Rel == "up" {
			assert.Contains(t, l.Href, "/opds/shelves?path=Cat")
			assert.Contains(t, l.Type, "kind=navigation")
		}
	}

	// BR-24b: URN escaping for tags/search and composite ID/Title for filtered /opds/books.
	_, _, tagsBody := opdsGet("/opds/tags")
	assert.Contains(t, string(tagsBody), "urn:bookroom:tag:Sci%20Fi")
	_, _, searchBody := opdsGet("/opds/search?q=hello%20world")
	assert.Contains(t, string(searchBody), "urn:bookroom:search:hello%20world")
	_, _, booksBody := opdsGet("/opds/books?sort=title&status=reading&tag=" + url.QueryEscape("Sci Fi"))
	assert.Contains(t, string(booksBody), "<id>urn:bookroom:books:sort:title:status:reading:tag:Sci%20Fi</id>")

	// BR-24c: OPDS page > 1_000_000 returns 400.
	code, _, _ = opdsGet("/opds/books?page=1000001")
	assert.Equal(t, 400, code)

	// BR-17: /api/opds/proxy preserves unencoded c++ in query while decoding percent-encoded https%3A URL.
	raw := e.expect(e.call("GET", "/api/opds/proxy?url="+upstream.URL+"/feed?q=c++&headers=%7B%7D", e.admin, nil), 200, nil)
	assert.Contains(t, string(raw), "q=c++")
	encRaw := e.expect(e.call("GET", "/api/opds/proxy?url="+url.QueryEscape(upstream.URL+"/feed?q=ok"), e.admin, nil), 200, nil)
	assert.Contains(t, string(encRaw), "q=ok")

	// BR-16: /api/opds/proxy enforces MaxUpload limit (413 on oversized stream).
	e.deps.Cfg.MaxUpload = 100
	e.expect(e.call("GET", "/api/opds/proxy?stream=true&url="+url.QueryEscape(upstream.URL+"/big"), e.admin, nil), 413, nil)
}
