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
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/library"
	"bookroom/internal/store"
	"bookroom/internal/testutil"
)

func TestMatchingAndScoring(t *testing.T) {
	assert.Equal(t, "三体i", normalize("三体 Ⅰ"))
	assert.Equal(t, "abc123", normalize("ＡＢＣ-１２３"))
	assert.InDelta(t, 1.0, similarity("凡人修仙传", "凡人 修仙传"), 0)
	assert.Less(t, similarity("凡人修仙传", "仙逆"), 0.3)
	// CJK 1-char & 2-char containment floor
	assert.GreaterOrEqual(t, similarity("三体", "三体全集"), 0.7)
	assert.Greater(t, similarity("道", "道诡异仙"), 0.4)

	q := Query{Title: "凡人修仙传", Author: "忘语"}
	assert.True(t, exactMatch(&Candidate{Metadata: candMeta("凡人修仙传", "忘语")}, q, true))
	assert.True(t, exactMatch(&Candidate{Metadata: candMeta("凡人修仙传", "[忘语]")}, q, true))
	assert.False(t, exactMatch(&Candidate{Metadata: candMeta("凡人修仙传", "别人")}, q, true), "same title, other author")
	isbnQ := Query{ISBN: "9787536692930"}
	c := Candidate{Metadata: candMeta("三体", "刘慈欣")}
	assert.False(t, exactMatch(&c, isbnQ, false), "no ISBN, no automatic match")
	c.ISBN = "9787536692930"
	assert.True(t, exactMatch(&c, isbnQ, false))

	strong := scoreWithRank(&Candidate{Metadata: c.Metadata, CoverURL: "x"}, Query{ISBN: c.ISBN, Title: "三体", Author: "刘慈欣"}, 0, 2)
	weak := scoreWithRank(&Candidate{Metadata: candMeta("三体", "刘慈欣")}, Query{ISBN: c.ISBN, Title: "三体", Author: "刘慈欣"}, 0, 2)
	assert.Equal(t, 100, strong)
	assert.Less(t, weak, 60, "an ISBN mismatch sinks the candidate")

	// Missing q.Author must not penalize candidate by 15 points.
	noQueryAuthor := scoreWithRank(&Candidate{Metadata: c.Metadata, CoverURL: "x"}, Query{ISBN: c.ISBN, Title: "三体"}, 0, 2)
	assert.Equal(t, 100, noQueryAuthor)
}

func candMeta(title, author string) library.Metadata {
	return library.Metadata{Title: title, Authors: []string{author}}
}

type stubProvider struct {
	id         string
	workType   api.WorkType
	desc       *Descriptor
	coverHdrs  func(*url.URL) http.Header
	resetCount atomic.Int32
	search     func(context.Context, Query) ([]Candidate, error)
	get        func(context.Context, string) (Candidate, error)
}

func (p *stubProvider) ID() string              { return p.id }
func (p *stubProvider) Name() string            { return p.id }
func (p *stubProvider) WorkType() api.WorkType  { return p.workType }
func (p *stubProvider) Enabled() (bool, string) { return true, "" }
func (p *stubProvider) Search(ctx context.Context, q Query) ([]Candidate, error) {
	return p.search(ctx, q)
}
func (p *stubProvider) Get(ctx context.Context, id string) (Candidate, error) { return p.get(ctx, id) }
func (p *stubProvider) ResetPause()                                           { p.resetCount.Add(1) }

type describableStub struct {
	*stubProvider
}

func (p *describableStub) Descriptor() Descriptor {
	return *p.desc
}

func (p *describableStub) CoverHeaders(u *url.URL) http.Header {
	if p.coverHdrs != nil {
		return p.coverHdrs(u)
	}
	return nil
}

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
	cov, ext := svc.fetchCover(ctx, healthy, coverSrv.URL+"/c.png")
	assert.Nil(t, cov)
	assert.Empty(t, ext)
	cov, ext = svc.fetchCover(ctx, healthy, "file:///etc/passwd")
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
	cov, ext = svc.fetchCover(ctx, healthy, coverSrv.URL+"/c.png")
	assert.Equal(t, "png", ext)
	assert.NotEmpty(t, cov)
}

func TestAutoFillCascadesCoreGapsAndDoesNotLoopOnSinglePausedProvider(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "cascade.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, true)
	require.NoError(t, err)

	const isbn = "9780765382030"
	p := testutil.WriteEPUB(t, dir, "gap.epub", testutil.EPUB{Title: "TBP", Author: "Liu", ISBN: isbn})
	b, _, err := lib.IngestFile(ctx, p, library.IngestOptions{})
	require.NoError(t, err)

	pPaused := &stubProvider{
		id: "p_paused", workType: api.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			return nil, &PauseError{Provider: "p_paused", RetryAt: time.Now().Add(time.Hour), StatusCode: 429}
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	pPartial := &stubProvider{
		id: "p_partial", workType: api.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			return []Candidate{{Provider: "p_partial", ProviderID: "1", Metadata: library.Metadata{Title: "TBP", ISBN: isbn}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) {
			return Candidate{Provider: "p_partial", ProviderID: "1", Metadata: library.Metadata{Title: "TBP", Publisher: "Tor"}}, nil
		},
	}
	pCompleter := &stubProvider{
		id: "p_completer", workType: api.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) {
			return []Candidate{{Provider: "p_completer", ProviderID: "2", Metadata: library.Metadata{Title: "TBP", ISBN: isbn}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) {
			return Candidate{Provider: "p_completer", ProviderID: "2", Metadata: library.Metadata{
				Title: "TBP", Description: "Cascaded description", Language: "en",
			}}, nil
		},
	}

	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), pPaused, pPartial, pCompleter)
	status, err := svc.autoFill(ctx, *b.WorkId)
	require.NoError(t, err)
	assert.Equal(t, string(api.Done), status, "match succeeds even though p_paused was paused")

	md, _, err := lib.Metadata(ctx, b.Hash)
	require.NoError(t, err)
	assert.Equal(t, "Tor", md.Publisher)
	assert.Equal(t, "Cascaded description", md.Description)
	assert.Equal(t, "en", md.Language)

	// When p_paused is paused and healthy p_miss returns 0 candidates, autoFill returns NoMatch instead of spinning.
	p2 := testutil.WriteEPUB(t, dir, "nomatch.epub", testutil.EPUB{Title: "Unlisted", Author: "Nobody", ISBN: "9780140449136"})
	b2, _, err := lib.IngestFile(ctx, p2, library.IngestOptions{})
	require.NoError(t, err)
	pMiss := &stubProvider{
		id: "p_miss", workType: api.WorkTypePublished,
		search: func(context.Context, Query) ([]Candidate, error) { return nil, nil },
		get:    func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}
	svc2 := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), pPaused, pMiss)
	status2, err := svc2.autoFill(ctx, *b2.WorkId)
	require.NoError(t, err)
	assert.Equal(t, string(api.NoMatch), status2)
}

func TestPausedProvider429PersistsAndBlocksApply(t *testing.T) {
	ctx := context.Background()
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

	job, err := svc.Enqueue(ctx, tb.Hash)
	require.NoError(t, err)
	assert.Equal(t, tb.Hash, job.Hash)
	require.NotNil(t, job.WorkId)
	assert.Equal(t, workID, *job.WorkId)
	assert.Equal(t, api.Pending, job.Status)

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

func TestRedactAndHTTPClientClassification(t *testing.T) {
	raw := `Get "https://example.com/v1?q=dune&key=my-secret-123&token=tok999": Bearer abc.def.ghi`
	red := RedactString(raw, "my-secret-123")
	assert.NotContains(t, red, "my-secret-123")
	assert.NotContains(t, red, "tok999")
	assert.NotContains(t, red, "abc.def.ghi")

	uErr := &url.Error{Op: "Get", URL: "https://api.example.com?api_key=sekret", Err: errors.New("boom sekret")}
	rErr := RedactError(uErr, "sekret")
	assert.NotContains(t, rErr.Error(), "sekret")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/401":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, "bad token")
		case "/403-quota":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"errors":[{"reason":"dailyLimitExceeded"}]}}`)
		case "/418":
			w.WriteHeader(http.StatusTeapot)
			fmt.Fprint(w, "robot detected")
		case "/500":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "server down")
		case "/xml":
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<book><title>Dune</title></book>`)
		}
	}))
	defer srv.Close()

	c := NewHTTPClient("testsrc", 50, "", "topsecret")
	var out any
	err := c.GetJSON(context.Background(), srv.URL+"/401", nil, &out)
	var ae *AuthError
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, 401, ae.StatusCode)

	err = c.GetJSON(context.Background(), srv.URL+"/403-quota", nil, &out)
	var pe *PauseError
	require.ErrorAs(t, err, &pe)
	c.ResetPause()

	err = c.GetJSON(context.Background(), srv.URL+"/418", nil, &out)
	var abe *AntiBotError
	require.ErrorAs(t, err, &abe)

	err = c.GetJSON(context.Background(), srv.URL+"/500", nil, &out)
	var ue *UpstreamError
	require.ErrorAs(t, err, &ue)
	assert.Equal(t, 500, ue.StatusCode)

	var xbook struct {
		Title string `xml:"title"`
	}
	require.NoError(t, c.GetXML(context.Background(), srv.URL+"/xml", nil, &xbook))
	assert.Equal(t, "Dune", xbook.Title)
}

func TestSearchPreservesTitleOnISBNQueryAndSupportsWorkTypes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "search.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)

	ep := testutil.WriteEPUB(t, dir, "dune.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	b, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)

	var gotQuery Query
	pub := &describableStub{stubProvider: &stubProvider{
		id: "pub1", workType: api.WorkTypePublished,
		desc: &Descriptor{
			ID: "pub1", Name: "Pub1", WorkType: api.WorkTypePublished,
			WorkTypes:       []api.WorkType{api.WorkTypePublished, api.WorkTypeComic},
			DefaultPriority: 10, DefaultEnabled: true, DefaultRateLimit: 10,
		},
		search: func(_ context.Context, q Query) ([]Candidate, error) {
			gotQuery = q
			return []Candidate{{Provider: "pub1", ProviderID: "1", Metadata: library.Metadata{Title: "Dune", Authors: []string{"Frank Herbert"}, ISBN: q.ISBN}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}}
	wn := &describableStub{stubProvider: &stubProvider{
		id: "wn1", workType: api.WorkTypeWebnovel,
		desc: &Descriptor{
			ID: "wn1", Name: "WN1", WorkType: api.WorkTypeWebnovel,
			WorkTypes:       []api.WorkType{api.WorkTypeWebnovel},
			DefaultPriority: 20, DefaultEnabled: true, DefaultRateLimit: 10,
		},
		search: func(_ context.Context, q Query) ([]Candidate, error) {
			return []Candidate{{Provider: "wn1", ProviderID: "w1", Metadata: library.Metadata{Title: "Dune", Authors: []string{"Frank Herbert"}}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}}

	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), pub, wn)

	// Passing only mq.Isbn must NOT wipe cur.Title and cur.Author!
	res, err := svc.Search(ctx, b.Hash, api.MetadataQuery{Isbn: new("9780441172719"), WorkType: new(api.WorkTypeComic)})
	require.NoError(t, err)
	assert.Equal(t, "Dune", gotQuery.Title)
	assert.Equal(t, "Frank Herbert", gotQuery.Author)
	assert.Equal(t, "9780441172719", gotQuery.ISBN)
	require.Len(t, res.Candidates, 1, "comic workType excludes webnovel-only wn1 while keeping multi-WorkTypes pub1")
	assert.Equal(t, "pub1", res.Candidates[0].Provider)

	// Overriding WorkType to webnovel routes only to webnovel sources.
	res2, err := svc.Search(ctx, b.Hash, api.MetadataQuery{WorkType: new(api.WorkTypeWebnovel)})
	require.NoError(t, err)
	require.Len(t, res2.Candidates, 1)
	assert.Equal(t, "wn1", res2.Candidates[0].Provider)
}

func TestCoverHeadersAndCrossHostRedirectStripping(t *testing.T) {
	var targetReferer, targetAuth, targetCookie string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetReferer = r.Header.Get("Referer")
		targetAuth = r.Header.Get("Authorization")
		targetCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(append(testutil.PNG(t), make([]byte, 1200)...))
	}))
	defer targetSrv.Close()

	var firstReferer string
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstReferer = r.Header.Get("Referer")
		http.Redirect(w, r, targetSrv.URL+"/final.png", http.StatusFound)
	}))
	defer redirSrv.Close()

	prov := &describableStub{
		stubProvider: &stubProvider{
			id: "douban", workType: api.WorkTypePublished,
			desc: &Descriptor{ID: "douban", Name: "Douban"},
			coverHdrs: func(u *url.URL) http.Header {
				return http.Header{
					"Referer":       {"https://book.douban.com/"},
					"Authorization": {"Bearer leak"},
					"Cookie":        {"sid=secret"},
				}
			},
		},
	}

	svc := New(nil, nil, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), prov)
	// Reuse newCoverClient's CheckRedirect logic while allowing loopback in test transport.
	c := newCoverClient()
	c.Transport = http.DefaultTransport
	svc.SetCoverHTTPClient(c)

	cov, ext := svc.fetchCover(context.Background(), prov, redirSrv.URL+"/start.jpg")
	assert.Equal(t, "png", ext)
	assert.NotEmpty(t, cov)
	assert.Equal(t, "https://book.douban.com/", firstReferer)
	assert.Empty(t, targetReferer, "cross-host redirect must strip Referer")
	assert.Empty(t, targetAuth, "cross-host redirect must strip Authorization")
	assert.Empty(t, targetCookie, "cross-host redirect must strip Cookie")
}

func TestProviderManagementAndTestProbe(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "mgmt.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)

	pAuth := &describableStub{stubProvider: &stubProvider{
		id: "authprov", workType: api.WorkTypePublished,
		desc: &Descriptor{
			ID: "authprov", Name: "AuthProv", WorkType: api.WorkTypePublished,
			DefaultPriority: 10, DefaultEnabled: true, DefaultRateLimit: 1,
			RequiresAuth: true, AuthEnvVars: []string{"BOOKROOM_AUTHPROV_KEY"},
			SettingsSchema: []SettingField{
				{Key: "apiKey", Label: "Key", Type: "string", Secret: true, EnvVar: "BOOKROOM_AUTHPROV_KEY"},
				{Key: "contact", Label: "Contact", Type: "string", Secret: false},
			},
		},
		search: func(context.Context, Query) ([]Candidate, error) { return nil, nil },
		get:    func(context.Context, string) (Candidate, error) { return Candidate{}, ErrNotFound },
	}}
	pFree := &describableStub{stubProvider: &stubProvider{
		id: "freeprov", workType: api.WorkTypePublished,
		desc: &Descriptor{
			ID: "freeprov", Name: "FreeProv", WorkType: api.WorkTypePublished,
			DefaultPriority: 20, DefaultEnabled: true, DefaultRateLimit: 2,
			SettingsSchema: []SettingField{{Key: "contact", Label: "Contact", Type: "string"}},
			SampleQuery:    Query{Title: "Dune"},
		},
		search: func(context.Context, Query) ([]Candidate, error) {
			return []Candidate{{Provider: "freeprov", ProviderID: "d1", Metadata: library.Metadata{Title: "Dune"}}}, nil
		},
		get: func(context.Context, string) (Candidate, error) {
			return Candidate{Provider: "freeprov", ProviderID: "d1", Metadata: library.Metadata{Title: "Dune", Description: "Spice"}}, nil
		},
	}}

	svc := New(st, lib, time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), pAuth, pFree)

	// Secret write in settings -> 400.
	_, err = svc.UpdateProvider(ctx, "authprov", api.UpdateMetadataProviderRequest{
		Settings: json.RawMessage(`{"apiKey":"raw-secret"}`),
	})
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)

	// Force-enable unconfigured auth provider -> 409.
	_, err = svc.UpdateProvider(ctx, "authprov", api.UpdateMetadataProviderRequest{
		Enabled: json.RawMessage(`true`),
	})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, ae.Status)

	// TestProbe on unconfigured authprov -> missing_credentials.
	probeResp, err := svc.TestProvider(ctx, "authprov", api.TestMetadataProviderRequest{})
	require.NoError(t, err)
	assert.False(t, probeResp.Ok)
	assert.Equal(t, api.MissingCredentials, probeResp.Diagnosis.Category)

	// TestProbe on freeprov -> ok with TopCandidate.
	probeOK, err := svc.TestProvider(ctx, "freeprov", api.TestMetadataProviderRequest{})
	require.NoError(t, err)
	assert.True(t, probeOK.Ok)
	assert.Equal(t, api.Ok, probeOK.Diagnosis.Category)
	require.NotNil(t, probeOK.TopCandidate)
	assert.Equal(t, "Spice", *probeOK.TopCandidate.Description)

	// UpdateProvider priority & settings, then reset via null.
	updated, err := svc.UpdateProvider(ctx, "freeprov", api.UpdateMetadataProviderRequest{
		Priority:  json.RawMessage(`5`),
		RateLimit: json.RawMessage(`4.5`),
		Settings:  json.RawMessage(`{"contact":"ops@example.com"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, 5, *updated.Priority)
	assert.InDelta(t, 4.5, *updated.RateLimit, 1e-9)
	assert.Equal(t, "ops@example.com", (*updated.Settings)["contact"])

	// ReorderProviders writes 10, 20.
	reordered, err := svc.ReorderProviders(ctx, []string{"freeprov", "authprov"})
	require.NoError(t, err)
	assert.Equal(t, "freeprov", reordered[0].Id)
	assert.Equal(t, 10, *reordered[0].Priority)
	assert.Equal(t, "authprov", reordered[1].Id)
	assert.Equal(t, 20, *reordered[1].Priority)

	// Invalid reorder -> 400.
	_, err = svc.ReorderProviders(ctx, []string{"freeprov", "missing"})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)

	// ClearPause resets both DB paused_until and in-memory client pause.
	svc.pause(ctx, &PauseError{Provider: "freeprov", RetryAt: time.Now().Add(time.Hour), Reason: "429"})
	cleared, err := svc.ClearPause(ctx, "freeprov")
	require.NoError(t, err)
	assert.Nil(t, cleared.PausedUntil)
	assert.Equal(t, int32(1), pFree.resetCount.Load())
}
