package scrape

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/library"
	"bookroom/internal/store"
	"bookroom/internal/testutil"
)

func TestGoogleParsesVolumes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "k1", r.URL.Query().Get("key"))
		assert.Equal(t, "isbn:9787536692930", r.URL.Query().Get("q"))
		fmt.Fprint(w, `{"items":[{"id":"v1","volumeInfo":{"title":"三体","authors":["刘慈欣"],"publisher":"重庆出版社",
			"publishedDate":"2008-01","description":"<p>A &amp; B</p>","pageCount":302,"language":"zh",
			"industryIdentifiers":[{"type":"ISBN_10","identifier":"7536692935"},{"type":"ISBN_13","identifier":"9787536692930"}],
			"imageLinks":{"thumbnail":"http://books.google.com/t.jpg","small":"http://books.google.com/s.jpg"}}}]}`)
	}))
	defer srv.Close()
	g := NewGoogle("k1")
	g.Base = srv.URL
	ok, _ := g.Enabled()
	require.True(t, ok)
	cands, err := g.Search(context.Background(), Query{ISBN: "9787536692930"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "三体", c.Title)
	assert.Equal(t, "9787536692930", c.ISBN)
	assert.Equal(t, "A & B", c.Description)
	assert.Equal(t, "https://books.google.com/s.jpg", c.CoverURL, "largest size, https")
	assert.Equal(t, 302, *c.PageCount)
	ok, reason := NewGoogle("").Enabled()
	assert.False(t, ok)
	assert.Contains(t, reason, "GOOGLE_BOOKS_KEY")
}

func TestHardcoverSendsBearerAndParsesEditions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		var body struct {
			Query     string
			Variables map[string]any
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Contains(t, body.Query, "editions")
		assert.Equal(t, "9780765382030", body.Variables["isbn"])
		fmt.Fprint(w, `{"data":{"editions":[{"isbn_13":"9780765382030","publisher":{"name":"Tor"},
			"book":{"id":7,"title":"The Three-Body Problem","pages":400,"slug":"tbp","image":{"url":"https://img/x.jpg"},
			"contributions":[{"author":{"name":"Liu Cixin"}}]}}]}}`)
	}))
	defer srv.Close()
	h := NewHardcover("tok")
	h.Endpoint = srv.URL
	cands, err := h.Search(context.Background(), Query{ISBN: "9780765382030"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, "7:9780765382030", cands[0].ProviderID)
	assert.Equal(t, "Tor", cands[0].Publisher)
	assert.Equal(t, []string{"Liu Cixin"}, cands[0].Authors)
	assert.Equal(t, "https://hardcover.app/books/tbp", cands[0].SourceURL)

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"errors":[{"message":"invalid token"}]}`)
	}))
	defer bad.Close()
	h.Endpoint = bad.URL
	_, err = h.Search(context.Background(), Query{ISBN: "9780765382030"})
	assert.ErrorContains(t, err, "invalid token")
}

func xshServer(t *testing.T, remaining *int, calls *int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/authorization/token":
			user, pass, ok := r.BasicAuth()
			assert.True(t, ok && user == "app" && pass == "secret")
			body, _ := io.ReadAll(r.Body)
			assert.Equal(t, "grant_type=client_credentials", string(body))
			fmt.Fprint(w, `{"access_token":"T","token_type":"bearer","expires_in":172800}`)
			return
		}
		*calls++
		assert.Equal(t, "Bearer T", r.Header.Get("Authorization"))
		w.Header().Set("Ratelimit-Remaining", fmt.Sprint(*remaining))
		switch r.URL.Path {
		case "/v1/search":
			assert.Equal(t, "凡人修仙传", r.URL.Query().Get("q"))
			fmt.Fprint(w, `{"total":1,"page":1,"pages":1,"items":[{"id":549460,"title":"凡人修仙传",
				"title_html":"<mark>凡人修仙传</mark>","author":"忘语","category":"古典仙侠","status":"completed",
				"word_count":7183000,"intro_html":"已改编影视…","cover":"https://c/x.jpg"}]}`)
		case "/v1/works/549460":
			fmt.Fprint(w, `{"id":549460,"title":"凡人修仙传","author":"忘语","intro":"一个普通山村少年。",
				"cover":"https://c/x.jpg","genre":{"slug":"xianxia","name":"仙侠"},"category":{"site_name":"起点","names":["仙侠","古典仙侠"]},
				"tags":["凡人流"],"status":"completed","word_count":7183000,"chapter_count":2451,"latest_chapter":"完本感言",
				"latest_update":"2016-01-06T00:00:00Z"}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestXiaoshuohubTokenSearchAndQuota(t *testing.T) {
	remaining, calls := 500, 0
	srv := xshServer(t, &remaining, &calls)
	defer srv.Close()
	x := NewXiaoshuohub(true, srv.URL, "app", "secret")
	ctx := context.Background()
	cands, err := x.Search(ctx, Query{Title: "凡人修仙传", Author: "忘语"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, api.WorkTypeWebnovel, cands[0].WorkType)
	assert.Equal(t, "已改编影视…", cands[0].Description)

	full, err := x.Get(ctx, "549460")
	require.NoError(t, err)
	assert.Equal(t, "一个普通山村少年。", full.Description)
	assert.Equal(t, []string{"凡人流", "仙侠", "仙侠", "古典仙侠"}, full.Tags)
	require.NotNil(t, full.Webnovel)
	assert.Equal(t, int64(7183000), *full.Webnovel.WordCount)
	assert.Equal(t, 2451, *full.Webnovel.ChapterCount)
	assert.Equal(t, api.Completed, *full.Webnovel.Status)

	// Below the low-water mark the answer is still used, but the next call fails fast without spending quota.
	remaining = 3
	_, err = x.Get(ctx, "549460")
	require.NoError(t, err)
	before := calls
	_, err = x.Get(ctx, "549460")
	var qe *PauseError
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, before, calls, "no request was sent")
	_, err = x.Get(ctx, "abc")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestTooManyRequestsBecomesPauseError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	ol := NewOpenLibrary(true, "")
	ol.Base = srv.URL
	_, err := ol.Search(context.Background(), Query{ISBN: "9780765382030"})
	var qe *PauseError
	require.True(t, errors.As(err, &qe))
	assert.Equal(t, "openlibrary", qe.Provider)
}

const doubanPage = `<html><body>
<h1><span property="v:itemreviewed">三体</span></h1>
<div id="mainpic"><img src="https://img.doubanio.com/s1.jpg"></div>
<div id="info">
 <span><span class="pl"> 作者</span>: <a>刘慈欣</a></span><br/>
 <span class="pl">出版社:</span> 重庆出版社<br/>
 <span class="pl">出版年:</span> 2008-1<br/>
 <span class="pl">页数:</span> 302<br/>
 <span class="pl">丛书:</span> 中国科幻基石丛书<br/>
 <span class="pl">ISBN:</span> 9787536692930<br/>
</div>
<div id="link-report"><div class="intro"><p>文化大革命如火如荼进行的同时。</p><p>第二段。</p></div></div>
<div id="db-tags-section"><a class="tag">科幻</a><a class="tag">刘慈欣</a></div>
</body></html>`

func TestParseDouban(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(doubanPage))
	require.NoError(t, err)
	c := parseDouban(doc, "2567698", "https://book.douban.com")
	assert.Equal(t, "三体", c.Title)
	assert.Equal(t, []string{"刘慈欣"}, c.Authors)
	assert.Equal(t, "重庆出版社", c.Publisher)
	assert.Equal(t, "2008-1", c.Published)
	assert.Equal(t, 302, *c.PageCount)
	assert.Equal(t, "9787536692930", c.ISBN)
	assert.Equal(t, "中国科幻基石丛书", c.Series)
	assert.Equal(t, "文化大革命如火如荼进行的同时。\n第二段。", c.Description)
	assert.Equal(t, []string{"科幻", "刘慈欣"}, c.Tags)
	ok, _ := NewDouban(false).Enabled()
	assert.False(t, ok, "scraping is opt-in")
}

func TestMatchingAndScoring(t *testing.T) {
	assert.Equal(t, "三体ⅰ", normalize("三体 Ⅰ"))
	assert.Equal(t, "abc123", normalize("ＡＢＣ-１２３"))
	assert.InDelta(t, 1.0, similarity("凡人修仙传", "凡人 修仙传"), 0)
	assert.Less(t, similarity("凡人修仙传", "仙逆"), 0.3)

	q := Query{Title: "凡人修仙传", Author: "忘语"}
	assert.True(t, exactMatch(&Candidate{Metadata: candMeta("凡人修仙传", "忘语")}, q, true))
	assert.False(t, exactMatch(&Candidate{Metadata: candMeta("凡人修仙传", "别人")}, q, true), "same title, other author")
	isbnQ := Query{ISBN: "9787536692930"}
	c := Candidate{Metadata: candMeta("三体", "刘慈欣")}
	assert.False(t, exactMatch(&c, isbnQ, false), "no ISBN, no automatic match")
	c.ISBN = "9787536692930"
	assert.True(t, exactMatch(&c, isbnQ, false))

	strong := score(&Candidate{Metadata: c.Metadata, CoverURL: "x"}, Query{ISBN: c.ISBN, Title: "三体", Author: "刘慈欣"}, "googlebooks")
	weak := score(&Candidate{Metadata: candMeta("三体", "刘慈欣")}, Query{ISBN: c.ISBN, Title: "三体", Author: "刘慈欣"}, "googlebooks")
	assert.Equal(t, 100, strong)
	assert.Less(t, weak, 60, "an ISBN mismatch sinks the candidate")
}

func candMeta(title, author string) library.Metadata {
	return library.Metadata{Title: title, Authors: []string{author}}
}

func TestGoogleSearchUsesSpaceBeforeInauthor(t *testing.T) {
	var gotQ, gotRaw string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQ = r.URL.Query().Get("q")
		gotRaw = r.URL.RawQuery
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer srv.Close()
	g := NewGoogle("k1")
	g.Base = srv.URL
	_, err := g.Search(context.Background(), Query{Title: "Dune", Author: "Frank Herbert"})
	require.NoError(t, err)
	assert.Equal(t, `intitle:"Dune" inauthor:"Frank Herbert"`, gotQ)
	assert.NotContains(t, gotRaw, "%2Binauthor")
}

func TestHardcoverGetRetainsEditionPublisher(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Contains(t, body.Query, "editions(limit: 1)")
		fmt.Fprint(w, `{"data":{"books_by_pk":{"id":7,"title":"The Three-Body Problem","pages":400,"slug":"tbp",
			"contributions":[{"author":{"name":"Liu Cixin"}}],
			"editions":[{"isbn_13":"9780765382030","publisher":{"name":"Tor Books"}}]}}}`)
	}))
	defer srv.Close()
	h := NewHardcover("tok")
	h.Endpoint = srv.URL
	c, err := h.Get(context.Background(), "7")
	require.NoError(t, err)
	assert.Equal(t, "Tor Books", c.Publisher)
	assert.Equal(t, "9780765382030", c.ISBN)
}

func TestXiaoshuohubRejectsEmptyToken(t *testing.T) {
	var tokenCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/authorization/token" {
			tokenCalls.Add(1)
			fmt.Fprint(w, `{"access_token":"","expires_in":3600}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	x := NewXiaoshuohub(true, srv.URL, "app", "secret")
	_, err := x.Search(context.Background(), Query{Title: "T"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty access_token")
	assert.Empty(t, x.token)
	assert.True(t, x.expires.IsZero())
	assert.Equal(t, int32(1), tokenCalls.Load())
}

func TestDoubanGetLimitsBodySize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<html><body><h1><span property="v:itemreviewed">BigBook</span></h1><!--`)
		chunk := strings.Repeat("a", 64*1024)
		for range 300 { // ~19.2 MiB > 16 MiB cap
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
		_, _ = fmt.Fprint(w, `--></body></html>`)
	}))
	defer srv.Close()
	d := NewDouban(true)
	d.Base = srv.URL
	c, err := d.Get(context.Background(), "12345")
	require.NoError(t, err)
	assert.Equal(t, "BigBook", c.Title)
}

type stubProvider struct {
	id       string
	workType api.WorkType
	search   func(context.Context, Query) ([]Candidate, error)
	get      func(context.Context, string) (Candidate, error)
}

func (p *stubProvider) ID() string              { return p.id }
func (p *stubProvider) Name() string            { return p.id }
func (p *stubProvider) WorkType() api.WorkType  { return p.workType }
func (p *stubProvider) Enabled() (bool, string) { return true, "" }
func (p *stubProvider) Search(ctx context.Context, q Query) ([]Candidate, error) {
	return p.search(ctx, q)
}
func (p *stubProvider) Get(ctx context.Context, id string) (Candidate, error) { return p.get(ctx, id) }

func TestAutoFillContinuesPastNonPauseErrorAndFetchCoverSSRF(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "sc.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)

	const isbn = "9780765382030"
	p := testutil.WriteEPUB(t, dir, "tbp.epub", testutil.EPUB{Title: "TBP", Author: "Liu", ISBN: isbn})
	b, _, err := lib.IngestFile(ctx, p, library.IngestOptions{})
	require.NoError(t, err)

	// Cover server on loopback: default SSRF-hardened fetchCover must refuse it!
	bigPNG := append(testutil.PNG(t), make([]byte, 1200)...)
	coverSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(bigPNG)
	}))
	defer coverSrv.Close()

	failing := &stubProvider{
		id: "p1", workType: api.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) { return nil, errors.New("HTTP 500 boom") },
		get:    func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	healthy := &stubProvider{
		id: "p2", workType: api.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			return []Candidate{{Provider: "p2", ProviderID: "ok1", Metadata: library.Metadata{Title: "TBP", ISBN: isbn, Publisher: "Tor"}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) {
			return Candidate{Provider: "p2", ProviderID: "ok1", CoverURL: coverSrv.URL + "/c.png",
				Metadata: library.Metadata{Title: "TBP", Description: "Filled by second provider"}}, nil
		},
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := New(st, lib, time.Millisecond, log, failing, healthy)

	// Verify SSRF guard blocks loopback cover URL by default.
	cov, ext := svc.fetchCover(ctx, coverSrv.URL+"/c.png")
	assert.Nil(t, cov)
	assert.Empty(t, ext)
	cov, ext = svc.fetchCover(ctx, "file:///etc/passwd")
	assert.Nil(t, cov)
	assert.Empty(t, ext)

	// autoFill continues past failing p1, succeeds on p2, and preserves candidate Publisher.
	require.NotNil(t, b.WorkId)
	status, err := svc.autoFill(ctx, *b.WorkId)
	require.NoError(t, err)
	assert.Equal(t, string(api.Done), status)
	md, hasCover, err := lib.Metadata(ctx, b.Hash)
	require.NoError(t, err)
	assert.Equal(t, "Filled by second provider", md.Description)
	assert.Equal(t, "Tor", md.Publisher)
	assert.False(t, hasCover, "loopback cover must have been blocked by SSRF guard")

	// With a test client injected, valid cover fetch succeeds.
	svc.SetCoverHTTPClient(coverSrv.Client())
	cov, ext = svc.fetchCover(ctx, coverSrv.URL+"/c.png")
	assert.Equal(t, "png", ext)
	assert.NotEmpty(t, cov)
}

func TestHardcoverGetFiltersByEncodedISBNAndStripsHTML(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/works/"):
			fmt.Fprint(w, `{"key":"/works/OL1W","title":"T","description":"<p>Line &amp; <b>two</b></p>"}`)
			return
		case strings.HasPrefix(r.URL.Path, "/books/"):
			fmt.Fprint(w, `{"isbn_13":["9780765382030"],"works":[{"key":"/works/OL1W"}]}`)
			return
		}
		var body struct {
			Query     string
			Variables map[string]any
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Contains(t, body.Query, `where: {isbn_13: {_eq: $isbn}}, limit: 1`)
		assert.Equal(t, "9780765382030", body.Variables["isbn"])
		fmt.Fprint(w, `{"data":{"books_by_pk":{"id":7,"title":"The Three-Body Problem","description":"<p>A &amp; <em>B</em></p>",
			"editions":[{"isbn_13":"9780765382030","publisher":{"name":"Matched Edition"}}]}}}`)
	}))
	defer srv.Close()

	h := NewHardcover("tok")
	h.Endpoint = srv.URL
	c, err := h.Get(context.Background(), "7:9780765382030")
	require.NoError(t, err)
	assert.Equal(t, "Matched Edition", c.Publisher)
	assert.Equal(t, "A & B", c.Description)

	ol := NewOpenLibrary(true, "")
	ol.Base = srv.URL
	oc, err := ol.Get(context.Background(), "OL1W")
	require.NoError(t, err)
	assert.Equal(t, "Line & two", oc.Description)
}

func TestPausedProvider429PersistsAndBlocksApply(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	ol := NewOpenLibrary(true, "")
	ol.Base = srv.URL
	ctx := context.Background()
	_, err := ol.Search(ctx, Query{ISBN: "9780765382030"})
	var qe *PauseError
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, int32(1), hits.Load())

	// Second call skips HTTP request completely while provider client pause is active.
	_, err = ol.Search(ctx, Query{ISBN: "9780765382030"})
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, int32(1), hits.Load())

	// Service.Apply persists PauseError and short-circuits subsequent Apply calls with 429 + Retry-After.
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "sc.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, true)
	require.NoError(t, err)
	p := testutil.WriteEPUB(t, dir, "p.epub", testutil.EPUB{Title: "P", Author: "A", ISBN: "9780765382030"})
	b, _, err := lib.IngestFile(ctx, p, library.IngestOptions{})
	require.NoError(t, err)

	var getCalls atomic.Int32
	pausedProv := &stubProvider{
		id: "paused-prov", workType: api.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) { return nil, nil },
		get: func(context.Context, string) (Candidate, error) {
			getCalls.Add(1)
			return Candidate{}, &PauseError{Provider: "paused-prov", RetryAt: time.Now().Add(time.Minute)}
		},
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), pausedProv)
	req := api.ApplyMetadataRequest{Provider: "paused-prov", ProviderId: "1"}
	_, err = svc.Apply(ctx, "u1", b.Hash, req)
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, ae.Status)
	assert.NotEmpty(t, ae.Header.Get("Retry-After"))
	assert.Equal(t, int32(1), getCalls.Load())

	_, err = svc.Apply(ctx, "u1", b.Hash, req)
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, ae.Status)
	assert.NotEmpty(t, ae.Header.Get("Retry-After"))
	assert.Equal(t, int32(1), getCalls.Load(), "paused provider must not be hit again on Apply")
}

func TestEnqueueDisabledAndAutoFillWorkTypeGuard(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "sc.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)
	ep := testutil.WriteEPUB(t, dir, "c.epub", testutil.EPUB{Title: "ComicWork", Author: "Artist"})
	b, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	var webnovelCalls atomic.Int32
	wn := &stubProvider{
		id: "wn", workType: api.WorkTypeWebnovel,
		search: func(context.Context, Query) ([]Candidate, error) {
			webnovelCalls.Add(1)
			return []Candidate{{Provider: "wn", ProviderID: "1", Metadata: library.Metadata{Title: "ComicWork", Authors: []string{"Artist"}, Description: "WN"}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) {
			return Candidate{Provider: "wn", ProviderID: "1", Metadata: library.Metadata{Title: "ComicWork", Authors: []string{"Artist"}, Description: "WN"}}, nil
		},
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), wn)

	_, err = svc.Enqueue(ctx, b.Hash)
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, ae.Status)

	_, err = lib.ApplyMetadata(ctx, b.Hash, &library.Metadata{WorkType: api.WorkTypeComic}, []api.MetadataField{api.MetadataFieldWorkType}, true, "")
	require.NoError(t, err)
	require.NotNil(t, b.WorkId)
	_, err = svc.autoFill(ctx, *b.WorkId)
	require.NoError(t, err)
	assert.Equal(t, int32(0), webnovelCalls.Load(), "comic book must not query webnovel provider")

	ep2 := testutil.WriteEPUB(t, dir, "w.epub", testutil.EPUB{Title: "WebWork", Author: "Author"})
	b2, _, err := lib.IngestFile(ctx, ep2, library.IngestOptions{})
	require.NoError(t, err)
	wn.search = func(context.Context, Query) ([]Candidate, error) {
		webnovelCalls.Add(1)
		return []Candidate{{Provider: "wn", ProviderID: "2", Metadata: library.Metadata{Title: "WebWork", Authors: []string{"Author"}, Description: "WN"}}}, nil
	}
	wn.get = func(context.Context, string) (Candidate, error) {
		return Candidate{Provider: "wn", ProviderID: "2", Metadata: library.Metadata{Title: "WebWork", Authors: []string{"Author"}, Description: "WN"}}, nil
	}
	require.NotNil(t, b2.WorkId)
	_, err = svc.autoFill(ctx, *b2.WorkId)
	require.NoError(t, err)
	assert.Equal(t, int32(1), webnovelCalls.Load(), "unknown work_type may query webnovel provider")
}

func TestEnqueueAndWorkQueueMultiFormat(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "sc_work.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, true)
	require.NoError(t, err)

	ep := testutil.WriteEPUB(t, dir, "multi.epub", testutil.EPUB{Title: "MultiBook", Author: "Writer", ISBN: "9780765382030"})
	eb, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)
	require.NotNil(t, eb.WorkId)
	workID := *eb.WorkId

	txt := testutil.WriteFile(t, dir, "MultiBook - Writer.txt", []byte("Chapter 1\nHello world."))
	tb, _, err := lib.IngestFile(ctx, txt, library.IngestOptions{WorkID: workID})
	require.NoError(t, err)
	require.NotNil(t, tb.WorkId)
	assert.Equal(t, workID, *tb.WorkId)

	prov := &stubProvider{
		id: "pub", workType: api.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			return []Candidate{{Provider: "pub", ProviderID: "m1", Metadata: library.Metadata{Title: "MultiBook", ISBN: "9780765382030"}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) {
			return Candidate{Provider: "pub", ProviderID: "m1", Metadata: library.Metadata{Title: "MultiBook", Description: "Work-level scraped summary", Publisher: "PubHouse"}}, nil
		},
	}
	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), prov)

	// Enqueue via secondary TXT hash must resolve workID, return both Hash and WorkId, and deduplicate on work_id.
	job, err := svc.Enqueue(ctx, tb.Hash)
	require.NoError(t, err)
	assert.Equal(t, tb.Hash, job.Hash)
	require.NotNil(t, job.WorkId)
	assert.Equal(t, workID, *job.WorkId)
	assert.Equal(t, api.Pending, job.Status)

	// Unknown hash returns 404.
	_, err = svc.Enqueue(ctx, strings.Repeat("0", 32))
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, ae.Status)

	due, err := st.Q.NextDueScrapeJob(ctx, time.Now().Add(time.Second).UnixMilli())
	require.NoError(t, err)
	assert.Equal(t, workID, due.WorkID)
	svc.process(ctx, due)

	storedJob, err := st.Q.GetScrapeJob(ctx, workID)
	require.NoError(t, err)
	assert.Equal(t, string(api.Done), storedJob.Status)

	gotEPUB, err := lib.GetByHash(ctx, "", eb.Hash)
	require.NoError(t, err)
	require.NotNil(t, gotEPUB.Description)
	assert.Equal(t, "Work-level scraped summary", *gotEPUB.Description)

	gotTXT, err := lib.GetByHash(ctx, "", tb.Hash)
	require.NoError(t, err)
	require.NotNil(t, gotTXT.Description)
	assert.Equal(t, "Work-level scraped summary", *gotTXT.Description)
}
