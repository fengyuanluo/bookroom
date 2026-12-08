package httpapi_test

import (
	"bytes"
	"context"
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

	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/proxy"
	"bookroom/internal/scrape"
	"bookroom/internal/testutil"
)

type stubHTTPProvider struct {
	id       string
	workType model.WorkType
	search   func(context.Context, scrape.Query) ([]scrape.Candidate, error)
	get      func(context.Context, string) (scrape.Candidate, error)
}

func (p *stubHTTPProvider) ID() string               { return p.id }
func (p *stubHTTPProvider) Name() string             { return p.id }
func (p *stubHTTPProvider) WorkType() model.WorkType { return p.workType }
func (p *stubHTTPProvider) Enabled() (bool, string)  { return true, "" }
func (p *stubHTTPProvider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	return p.search(ctx, q)
}
func (p *stubHTTPProvider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	return p.get(ctx, id)
}

// regression: BR-1 — HTTP middleware double-slash canonicalization across OpenAPI validator, errors, and SPA fallback.
func TestHTTPMiddlewareDoubleSlashCanonicalization(t *testing.T) {
	e := newEnv(t)

	e.expect(e.call("POST", "//api/v1/users", e.admin, map[string]any{}), 400, nil)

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

// regression: BR-5, BR-6, BR-23 — import singleflight auth scoping, cover race, and refresh 409 when ScrapeAuto is off.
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

	prov := &stubHTTPProvider{
		id: "raceprov", workType: model.WorkTypePublished,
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

	var imported book
	e.expect(e.call("POST", "/api/v1/books/import", e.admin, map[string]any{
		"url":      srv.URL + "/book-nocov",
		"coverUrl": srv.URL + "/cover-explicit.png",
	}), 201, &imported)
	assert.True(t, imported.HasCover)

	require.Eventually(t, func() bool {
		var cur book
		e.expect(e.call("GET", "/api/v1/books/"+imported.Hash, e.admin, nil), 200, &cur)
		return cur.Description == "Scraped desc"
	}, 2*time.Second, 20*time.Millisecond)
	covResp := e.call("GET", "/api/v1/books/"+imported.Hash+"/cover", e.admin, nil)
	gotCov := e.expect(covResp, 200, nil)
	assert.Equal(t, covA, gotCov, "explicit coverUrl must survive background auto-scrape")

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

	e.deps.Cfg.ScrapeAuto = false
	e.expect(e.call("POST", "/api/v1/books/"+fast.Hash+"/metadata/refresh", e.admin, nil), 409, nil)
}

// regression: BR-8, BR-12, BR-24c — explore parameter intersections, limit/workType validation, and page bounds.
func TestExploreParamsANDLimitWorkTypeAndPageBounds(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	ep1 := testutil.WriteEPUB(t, dir, "sub.epub", testutil.EPUB{Title: "SubShelf", Author: "A", Subjects: []string{"SciFi", "Space"}})
	ep2 := testutil.WriteEPUB(t, dir, "one.epub", testutil.EPUB{Title: "OneTag", Author: "B", Subjects: []string{"SciFi"}})
	var b1, b2 book
	e.expect(e.upload(e.admin, ep1, "shelf", "小说/仙侠"), 201, &b1)
	e.expect(e.upload(e.admin, ep2, "shelf", "历史"), 201, &b2)
	e.expect(e.call("PUT", "/api/v1/books/"+b1.Hash+"/state", e.admin, map[string]any{"readingStatus": "reading"}), 200, nil)

	var page struct {
		Items []book `json:"items"`
		Total int    `json:"total"`
	}
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&kindId="+url.QueryEscape("shelf:小说")+"&shelf="+url.QueryEscape("小说"), e.admin, nil), 200, &page)
	assert.Equal(t, 1, page.Total)
	assert.Equal(t, b1.Hash, page.Items[0].Hash)

	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&kindId=tag:SciFi&tag=Space", e.admin, nil), 200, &page)
	assert.Equal(t, 1, page.Total)
	assert.Equal(t, b1.Hash, page.Items[0].Hash)

	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&kindId=status:reading&status=finished", e.admin, nil), 200, &page)
	assert.Equal(t, 0, page.Total)

	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&limit=500", e.admin, nil), 200, &page)
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&limit=501", e.admin, nil), 400, nil)
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&workType=comic", e.admin, nil), 200, &page)
	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&workType=document", e.admin, nil), 200, &page)

	e.expect(e.call("GET", "/api/v1/explore/books?sourceId=library&page=1000001", e.admin, nil), 400, nil)
}

// regression: SEC-P1-4 — trusted proxy validation and rejected malformed X-Forwarded-Host headers.
func TestTrustedProxiesAndForwardedHostValidation(t *testing.T) {
	e := newEnv(t)

	var up struct {
		UploadURL string `json:"uploadUrl"`
	}
	e.expect(e.call("POST", "/api/storage/upload", e.admin, map[string]any{"fileName": "a.txt", "fileSize": 1},
		"X-Forwarded-Proto", "https", "X-Forwarded-Host", "evil.example.com"), 200, &up)
	assert.NotContains(t, up.UploadURL, "evil.example.com")
	assert.True(t, strings.HasPrefix(up.UploadURL, e.srv.URL+"/"))

	e.deps.Cfg.TrustedProxies = []string{"127.0.0.1"}
	trustedSrv := newServer(t, e)
	e.expect(e.call("POST", trustedSrv+"/api/storage/upload", e.admin, map[string]any{"fileName": "b.txt", "fileSize": 1},
		"X-Forwarded-Proto", "https", "X-Forwarded-Host", "books.example.com:8443"), 200, &up)
	assert.True(t, strings.HasPrefix(up.UploadURL, "https://books.example.com:8443/"))

	for _, badHost := range []string{"evil.com@good.com", "evil.com/path", "evil.com?x=1", "evil.com#x", "a.com,b.com"} {
		e.expect(e.call("POST", trustedSrv+"/api/storage/upload", e.admin, map[string]any{"fileName": "c.txt", "fileSize": 1},
			"X-Forwarded-Host", badHost), 200, &up)
		assert.NotContains(t, up.UploadURL, "evil.com", badHost)
		assert.NotContains(t, up.UploadURL, "a.com", badHost)
	}
}

// regression: BE-P2-1 — GoTrue logout validates scope and revokes refresh tokens.
func TestGotrueLogoutScopeValidationAndRevocation(t *testing.T) {
	e := newEnv(t)
	var sess struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	e.expect(e.call("POST", "/auth/v1/token?grant_type=password", "", map[string]string{"email": "admin", "password": "adminpass"}), 200, &sess)
	e.expect(e.call("POST", "/auth/v1/logout?scope=bogus", sess.AccessToken, nil), 400, nil)
	e.expect(e.call("POST", "/auth/v1/logout?scope=local", sess.AccessToken, nil), 204, nil)
	e.expect(e.call("POST", "/auth/v1/token?grant_type=refresh_token", "", map[string]string{"refresh_token": sess.RefreshToken}), 401, nil)
}

// regression: BE-P2-5 — reading stats validate IANA tz parameter.
func TestStatsBooksTimezoneValidation(t *testing.T) {
	e := newEnv(t)
	e.expect(e.call("GET", "/api/v1/stats/books?tz=Asia/Shanghai", e.admin, nil), 200, nil)
	e.expect(e.call("GET", "/api/v1/stats/books?tz=Mars/Base", e.admin, nil), 400, nil)
}

// regression: BE-P3-1 — OPDS proxy selects exact url parameter when unrelated foo_url query params are present.
func TestOPDSProxyQueryParamSelection(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = io.WriteString(w, `<feed><title>OK</title></feed>`)
	}))
	defer upstream.Close()
	pxEnv := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})
	body := pxEnv.expect(pxEnv.call("GET", "/api/opds/proxy?foo_url=http://ignored.invalid&url="+url.QueryEscape(upstream.URL+"/feed"), pxEnv.admin, nil), 200, nil)
	assert.Equal(t, `<feed><title>OK</title></feed>`, string(body))
}

// regression: BE-P3-1 — SPA WebDir serves index.html for frontend routes and 404 for unknown /opds subpaths.
func TestSPAWebDirFallbackRouting(t *testing.T) {
	e := newEnv(t)
	web := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(web, "index.html"), []byte("<html>spa</html>"), 0o644))
	e.deps.Cfg.WebDir = web
	webSrv := newServer(t, e)
	resp, err := http.Get(webSrv + "/opds-guide")
	require.NoError(t, err)
	assert.Equal(t, "<html>spa</html>", string(e.expect(resp, 200, nil)))
	resp, err = http.Get(webSrv + "/opds/does-not-exist")
	require.NoError(t, err)
	e.expect(resp, 404, nil)
}

// regression: ListBooks query searches match tags in addition to title/author/series.
func TestListBooksSearchMatchesTags(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	p1 := testutil.WriteEPUB(t, dir, "xianxia.epub", testutil.EPUB{
		Title:    "青莲剑歌",
		Author:   "墨白",
		Subjects: []string{"古典修真", "SpaceOpera"},
	})
	p2 := testutil.WriteEPUB(t, dir, "other.epub", testutil.EPUB{
		Title:    "百年孤独",
		Author:   "加西亚·马尔克斯",
		Subjects: []string{"魔幻现实主义"},
	})
	var b1, b2 book
	e.expect(e.upload(e.admin, p1), 201, &b1)
	e.expect(e.upload(e.admin, p2), 201, &b2)

	var page struct {
		Items []book
		Total int
	}
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("修真"), e.admin, nil), 200, &page)
	require.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, b1.Hash, page.Items[0].Hash)

	e.expect(e.call("GET", "/api/v1/books?q=spaceopera", e.admin, nil), 200, &page)
	require.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, b1.Hash, page.Items[0].Hash)

	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("克苏鲁"), e.admin, nil), 200, &page)
	assert.Equal(t, 0, page.Total)
	assert.Empty(t, page.Items)
}
