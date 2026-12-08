package httpapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	sdkclient "github.com/fengyuanluo/bookroom-sdk/client"
	"github.com/fengyuanluo/bookroom-sdk/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/proxy"
	"bookroom/internal/testutil"
)

func TestListBooksSearchPrecisionDerivativeDemotionAndRanking(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	// Upload canonical exact match first, followed by prefix, contains, series-only,
	// derivative (with cover), junk-author, and short-ASCII-tag leak books so default
	// created_at DESC ordering would put exact match last without relevance ranking.
	pExact := testutil.WriteEPUB(t, dir, "santi-exact.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", Subjects: []string{"科幻"}, Salt: "1",
	})
	pPrefix := testutil.WriteEPUB(t, dir, "santi-prefix.epub", testutil.EPUB{
		Title: "三体 第2部：黑暗森林", Author: "刘慈欣", Subjects: []string{"科幻"}, Salt: "2",
	})
	pContains := testutil.WriteEPUB(t, dir, "santi-contains.epub", testutil.EPUB{
		Title: "走进三体世界", Author: "科普作家", Salt: "3",
	})
	pSeries := testutil.WriteEPUB(t, dir, "santi-series.epub", testutil.EPUB{
		Title: "球状闪电", Author: "刘慈欣", Series: "三体", SeriesIndex: "0", Salt: "4",
	})
	pFanfic := testutil.WriteEPUB(t, dir, "santi-fanfic.epub", testutil.EPUB{
		Title: "三体同人：归零", Author: "同人作者", Cover: true, Salt: "5",
	})
	pGuide := testutil.WriteEPUB(t, dir, "santi-guide.epub", testutil.EPUB{
		Title: "三体深度解读", Author: "书评人", Cover: true, Salt: "6",
	})
	pJunkAuthor := testutil.WriteEPUB(t, dir, "junk-author.epub", testutil.EPUB{
		Title: "平凡的世界", Author: "未知作者", Salt: "7",
	})
	pTagLeak := testutil.WriteEPUB(t, dir, "tag-leak.epub", testutil.EPUB{
		Title: "Java编程思想", Author: "John Doe", Subjects: []string{"Classical"}, Salt: "8",
	})

	pEnExact := testutil.WriteEPUB(t, dir, "dune-exact.epub", testutil.EPUB{
		Title: "Dune", Author: "Frank Herbert", Salt: "9",
	})
	pEnPrefix := testutil.WriteEPUB(t, dir, "dune-prefix.epub", testutil.EPUB{
		Title: "Dune Messiah", Author: "Frank Herbert", Salt: "10",
	})
	pEnGuide := testutil.WriteEPUB(t, dir, "dune-guide.epub", testutil.EPUB{
		Title: "Dune Study Guide", Author: "Study Notes", Cover: true, Salt: "11",
	})

	var bExact, bPrefix, bContains, bSeries, bFanfic, bGuide, bJunkAuthor, bTagLeak api.Book
	var bEnExact, bEnPrefix, bEnGuide api.Book
	e.expect(e.upload(e.admin, pExact), 201, &bExact)
	e.expect(e.upload(e.admin, pPrefix), 201, &bPrefix)
	e.expect(e.upload(e.admin, pContains), 201, &bContains)
	e.expect(e.upload(e.admin, pSeries), 201, &bSeries)
	e.expect(e.upload(e.admin, pFanfic), 201, &bFanfic)
	e.expect(e.upload(e.admin, pGuide), 201, &bGuide)
	e.expect(e.upload(e.admin, pJunkAuthor), 201, &bJunkAuthor)
	e.expect(e.upload(e.admin, pTagLeak), 201, &bTagLeak)
	e.expect(e.upload(e.admin, pEnExact), 201, &bEnExact)
	e.expect(e.upload(e.admin, pEnPrefix), 201, &bEnPrefix)
	e.expect(e.upload(e.admin, pEnGuide), 201, &bEnGuide)

	// 1. Default search (omitted precision -> true): exact -> strong prefix -> contains -> demoted derivatives -> series metadata.
	var page api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("三体"), e.admin, nil), 200, &page)
	require.Equal(t, 6, page.Total)
	require.Len(t, page.Items, 6)
	assert.Equal(t, bExact.Hash, page.Items[0].Hash)
	assert.Equal(t, bPrefix.Hash, page.Items[1].Hash)
	assert.Equal(t, bContains.Hash, page.Items[2].Hash)
	assert.ElementsMatch(t, []string{bFanfic.Hash, bGuide.Hash}, []string{page.Items[3].Hash, page.Items[4].Hash})
	assert.Equal(t, bSeries.Hash, page.Items[5].Hash, "series metadata match preserved below title/author matches")
	require.NotNil(t, page.Items[0].MatchTier)
	assert.Equal(t, 4, *page.Items[0].MatchTier)
	require.NotNil(t, page.Items[1].MatchTier)
	assert.Equal(t, 3, *page.Items[1].MatchTier)
	require.NotNil(t, page.Items[2].MatchTier)
	assert.Equal(t, 2, *page.Items[2].MatchTier)
	require.NotNil(t, page.Items[5].MatchTier)
	assert.Equal(t, 1, *page.Items[5].MatchTier)
	require.NotNil(t, page.Items[2].Score)
	require.NotNil(t, page.Items[3].Score)
	assert.Greater(t, *page.Items[2].Score, *page.Items[3].Score, "non-derivative contains must outscore demoted derivative")

	// Explicit precision=true matches omitted default.
	var precTruePage api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("三体")+"&precision=true", e.admin, nil), 200, &precTruePage)
	require.Len(t, precTruePage.Items, 6)
	for i := range page.Items {
		assert.Equal(t, page.Items[i].Hash, precTruePage.Items[i].Hash)
	}

	// Query containing derivative marker does NOT penalize derivative match.
	var fanficPage api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("三体同人"), e.admin, nil), 200, &fanficPage)
	require.Equal(t, 1, fanficPage.Total)
	assert.Equal(t, bFanfic.Hash, fanficPage.Items[0].Hash)
	require.NotNil(t, fanficPage.Items[0].MatchTier)
	assert.Equal(t, 3, *fanficPage.Items[0].MatchTier)

	// English exact -> prefix -> demoted study guide, and unpenalized when query asks for study guide.
	var enPage api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q=Dune", e.admin, nil), 200, &enPage)
	require.Equal(t, 3, enPage.Total)
	assert.Equal(t, bEnExact.Hash, enPage.Items[0].Hash)
	assert.Equal(t, bEnPrefix.Hash, enPage.Items[1].Hash)
	assert.Equal(t, bEnGuide.Hash, enPage.Items[2].Hash)

	var enGuidePage api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("Dune Study Guide"), e.admin, nil), 200, &enGuidePage)
	require.Equal(t, 1, enGuidePage.Total)
	assert.Equal(t, bEnGuide.Hash, enGuidePage.Items[0].Hash)
	require.NotNil(t, enGuidePage.Items[0].MatchTier)
	assert.Equal(t, 4, *enGuidePage.Items[0].MatchTier)

	// 2. precision=true (and default) filters BucketNone zero-match SQL leaks while precision=false retains them.
	var junkPrec, junkAll api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("未知"), e.admin, nil), 200, &junkPrec)
	assert.Equal(t, 0, junkPrec.Total)
	assert.Empty(t, junkPrec.Items)

	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("未知")+"&precision=true", e.admin, nil), 200, &junkPrec)
	assert.Equal(t, 0, junkPrec.Total)

	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("未知")+"&precision=false", e.admin, nil), 200, &junkAll)
	require.Equal(t, 1, junkAll.Total)
	require.Len(t, junkAll.Items, 1)
	assert.Equal(t, bJunkAuthor.Hash, junkAll.Items[0].Hash)

	// Short ASCII query matching inside unrelated tag ("Classical" for q=c) is filtered when precision=true, kept when precision=false.
	var tagLeakPrec, tagLeakAll api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q=c", e.admin, nil), 200, &tagLeakPrec)
	for _, it := range tagLeakPrec.Items {
		assert.NotEqual(t, bTagLeak.Hash, it.Hash, "zero-match tag substring leak must be excluded when precision=true")
	}
	e.expect(e.call("GET", "/api/v1/books?q=c&precision=false", e.admin, nil), 200, &tagLeakAll)
	var sawTagLeak bool
	for _, it := range tagLeakAll.Items {
		if it.Hash == bTagLeak.Hash {
			sawTagLeak = true
		}
	}
	assert.True(t, sawTagLeak, "precision=false must retain SQL-matched zero-bucket item")

	// JSON punctuation query matching l.authors/l.tags brackets is filtered when precision=true, kept when precision=false.
	var punctPrec, punctAll api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("["), e.admin, nil), 200, &punctPrec)
	assert.Equal(t, 0, punctPrec.Total)
	assert.Empty(t, punctPrec.Items)
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("[")+"&precision=false", e.admin, nil), 200, &punctAll)
	assert.Equal(t, 11, punctAll.Total)

	// Invalid precision query parameter is rejected with 400 by OpenAPI validation.
	e.expect(e.call("GET", "/api/v1/books?q=Dune&precision=bogus", e.admin, nil), 400, nil)

	// Cursor pagination over relevance search returns all 6 items in exact ranked order,
	// and rejects using a relevance cursor with a different sort.
	var relP1, relP2, relP3 api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("三体")+"&limit=2", e.admin, nil), 200, &relP1)
	require.Len(t, relP1.Items, 2)
	assert.Equal(t, bExact.Hash, relP1.Items[0].Hash)
	assert.Equal(t, bPrefix.Hash, relP1.Items[1].Hash)
	require.NotNil(t, relP1.NextCursor)
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("三体")+"&limit=2&sort=title&cursor="+url.QueryEscape(*relP1.NextCursor), e.admin, nil), 400, nil)
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("三体")+"&limit=2&cursor="+url.QueryEscape(*relP1.NextCursor), e.admin, nil), 200, &relP2)
	require.Len(t, relP2.Items, 2)
	assert.Equal(t, bContains.Hash, relP2.Items[0].Hash)
	require.NotNil(t, relP2.NextCursor)
	e.expect(e.call("GET", "/api/v1/books?q="+url.QueryEscape("三体")+"&limit=2&cursor="+url.QueryEscape(*relP2.NextCursor), e.admin, nil), 200, &relP3)
	require.Len(t, relP3.Items, 2)
	assert.Equal(t, bSeries.Hash, relP3.Items[1].Hash)
	assert.Nil(t, relP3.NextCursor)

	// 3. Explicit sort=title still sorts alphabetically while filtering BucketNone when precision=true.
	var sortedSearch api.BookPage
	e.expect(e.call("GET", "/api/v1/books?q=Dune&sort=title&order=asc", e.admin, nil), 200, &sortedSearch)
	require.Len(t, sortedSearch.Items, 3)
	assert.Equal(t, "Dune", sortedSearch.Items[0].Title)
	assert.Equal(t, "Dune Messiah", sortedSearch.Items[1].Title)
	assert.Equal(t, "Dune Study Guide", sortedSearch.Items[2].Title)

	// 4. Verify bookroom-sdk/client Search & ExploreBooks precision round-trip against BookRoom.
	sdk, err := sdkclient.New(e.srv.URL, sdkclient.WithBearerToken(e.admin))
	require.NoError(t, err)
	ctx := context.Background()

	sdkDefault, err := sdk.Search(ctx, protocol.SearchBooksQuery{Q: "三体"})
	require.NoError(t, err)
	require.Len(t, sdkDefault.Items, 6)
	assert.Equal(t, bExact.Hash, sdkDefault.Items[0].Hash)
	assert.Equal(t, 4, sdkDefault.Items[0].MatchTier)

	sdkJunkDefault, err := sdk.Search(ctx, protocol.SearchBooksQuery{Q: "未知"})
	require.NoError(t, err)
	assert.Equal(t, 0, sdkJunkDefault.Total)

	sdkJunkFalse, err := sdk.Search(ctx, (protocol.SearchBooksQuery{Q: "未知"}).WithPrecision(false))
	require.NoError(t, err)
	require.Equal(t, 1, sdkJunkFalse.Total)
	assert.Equal(t, bJunkAuthor.Hash, sdkJunkFalse.Items[0].Hash)

	sdkExploreFalse, err := sdk.ExploreBooks(ctx, (protocol.ExploreBooksQuery{Q: "未知"}).WithPrecision(false))
	require.NoError(t, err)
	require.Equal(t, 1, sdkExploreFalse.Total)
	assert.Equal(t, bJunkAuthor.Hash, sdkExploreFalse.Items[0].Hash)
}

func TestSearchSourceProxyForwardsPrecisionParam(t *testing.T) {
	type recordedReq struct {
		path      string
		precision string
		hasPrec   bool
		stream    string
		q         string
	}
	var recorded []recordedReq
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		recorded = append(recorded, recordedReq{
			path:      r.URL.Path,
			precision: q.Get("precision"),
			hasPrec:   q.Has("precision"),
			stream:    q.Get("stream"),
			q:         q.Get("q"),
		})
		if q.Get("stream") == "1" {
			w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"type":"start","protocolVersion":1}` + "\n"))
			_, _ = w.Write([]byte(`{"type":"done","totalItems":0}` + "\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"items":[],"total":0}`)
	}))
	defer ext.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})

	for _, p := range []string{
		"/api/v1/books?q=" + url.QueryEscape("三体") + "&precision=false",
		"/api/v1/books?q=" + url.QueryEscape("三体") + "&precision=true",
		"/api/v1/books?q=" + url.QueryEscape("三体") + "&precision=false&stream=1",
		"/api/v1/explore/books?sourceId=leg_1&q=" + url.QueryEscape("三体") + "&precision=false",
	} {
		e.expect(e.call("POST", "/api/search-source/proxy", e.admin, map[string]any{
			"serverUrl": ext.URL,
			"path":      p,
			"method":    "GET",
		}), 200, nil)
	}

	require.Len(t, recorded, 4)
	assert.Equal(t, "/api/v1/books", recorded[0].path)
	assert.True(t, recorded[0].hasPrec)
	assert.Equal(t, "false", recorded[0].precision)
	assert.Equal(t, "三体", recorded[0].q)

	assert.Equal(t, "/api/v1/books", recorded[1].path)
	assert.True(t, recorded[1].hasPrec)
	assert.Equal(t, "true", recorded[1].precision)

	assert.Equal(t, "/api/v1/books", recorded[2].path)
	assert.True(t, recorded[2].hasPrec)
	assert.Equal(t, "false", recorded[2].precision)
	assert.Equal(t, "1", recorded[2].stream)

	assert.Equal(t, "/api/v1/explore/books", recorded[3].path)
	assert.True(t, recorded[3].hasPrec)
	assert.Equal(t, "false", recorded[3].precision)
}
