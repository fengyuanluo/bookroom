package openlibrary

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

func TestTooManyRequestsBecomesPauseError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	ol := New(true, "")
	ol.Base = srv.URL
	ol.c.SetHTTPClient(srv.Client())
	_, err := ol.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	var qe *scrape.PauseError
	require.True(t, errors.As(err, &qe))
	assert.Equal(t, "openlibrary", qe.Provider)
}

func TestOpenLibraryGetStripsHTMLAndShortCircuitsPause(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case r.URL.Path == "/works/OL1W.json":
			fmt.Fprint(w, `{"key":"/works/OL1W","title":"T","description":"<p>Line &amp; <b>two</b></p>"}`)
		case r.URL.Path == "/search.json":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ol := New(true, "")
	ol.Base = srv.URL
	ol.c.SetHTTPClient(srv.Client())
	oc, err := ol.Get(context.Background(), "OL1W")
	require.NoError(t, err)
	assert.Equal(t, "Line & two", oc.Description)

	hits.Store(0)
	_, err = ol.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	var qe *scrape.PauseError
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, int32(1), hits.Load())

	_, err = ol.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, int32(1), hits.Load())

	ol.ResetPause()
	_, err = ol.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, int32(2), hits.Load(), "ResetPause clears in-memory cooldown")
}

func TestOpenLibrarySearchAvoidsMultiEditionPollutionAndMapsLanguages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"docs":[
			{"key":"/works/OL1W","title":"三体","author_name":["刘慈欣"],"isbn":["9788380622999","9787536692930"],
			 "cover_i":101,"first_publish_year":2008,"publisher":["Dom Wydawniczy Rebis","重庆出版社"],"language":["pol","chi","eng"]},
			{"key":"/works/OL2W","title":"活着","author_name":["余华"],"isbn":["9787506365437"],
			 "cover_i":102,"first_publish_year":1993,"publisher":["作家出版社"],"language":["zho"]}
		]}`)
	}))
	defer srv.Close()

	ol := New(true, "ops@example.com")
	ol.Base = srv.URL
	ol.Covers = srv.URL
	ol.c.SetHTTPClient(srv.Client())

	cands, err := ol.Search(context.Background(), scrape.Query{ISBN: "9787536692930"})
	require.NoError(t, err)
	require.Len(t, cands, 2)

	// Multi-edition doc must not pollute Publisher or Language with unrelated first elements.
	assert.Equal(t, "isbn:9787536692930", cands[0].ProviderID)
	assert.Equal(t, "9787536692930", cands[0].ISBN)
	assert.Empty(t, cands[0].Publisher)
	assert.Empty(t, cands[0].Language)
	assert.Equal(t, srv.URL+"/b/id/101-L.jpg?default=false", cands[0].CoverURL)

	// Single-edition doc keeps Publisher and normalizes ISO-639-2 language.
	assert.Equal(t, "OL2W", cands[1].ProviderID)
	assert.Equal(t, "作家出版社", cands[1].Publisher)
	assert.Equal(t, "zh", cands[1].Language)
	assert.Equal(t, srv.URL+"/b/id/102-L.jpg?default=false", cands[1].CoverURL)

	assert.Equal(t, "en", scrape.NormalizeLang("eng"))
	assert.Equal(t, "ja", scrape.NormalizeLang("/languages/jpn"))
	assert.Equal(t, "de", scrape.NormalizeLang("ger"))
	assert.Equal(t, "fr", scrape.NormalizeLang("fra"))
	assert.Equal(t, "ru", scrape.NormalizeLang("rus"))
	assert.Equal(t, "pl", scrape.NormalizeLang("pol"))
	assert.Equal(t, "es", scrape.NormalizeLang("spa"))
}

func TestOpenLibraryGetISBNUsesBooksAPIAndDecodesLanguage(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/books":
			assert.Equal(t, "ISBN:9787536692930", r.URL.Query().Get("bibkeys"))
			assert.Equal(t, "data", r.URL.Query().Get("jscmd"))
			fmt.Fprint(w, `{"ISBN:9787536692930":{
				"url":"https://openlibrary.org/books/OL1M",
				"title":"三体",
				"authors":[{"name":"刘慈欣"}],
				"publishers":[{"name":"重庆出版社"}],
				"publish_date":"2008",
				"number_of_pages":302,
				"subjects":[{"name":"Science fiction"}],
				"cover":{"large":"https://covers.openlibrary.org/b/id/777-L.jpg"}
			}}`)
		case "/isbn/9787536692930.json":
			fmt.Fprint(w, `{"title":"三体","languages":[{"key":"/languages/chi"}],"works":[{"key":"/works/OL1W"}]}`)
		case "/works/OL1W.json":
			fmt.Fprint(w, `{"title":"三体","description":{"value":"黑暗森林。"},"authors":[{"author":{"key":"/authors/OL2A"},"role":"Translator"},{"author":{"key":"/authors/OL1A"}}]}`)
		case "/authors/OL1A.json", "/authors/OL2A.json":
			t.Fatalf("authors API must not be called when /api/books already returned authors")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ol := New(true, "ops@example.com")
	ol.Base = srv.URL
	ol.c.SetHTTPClient(srv.Client())
	ol.c.SetRateLimit(50)

	c, err := ol.Get(context.Background(), "isbn:9787536692930")
	require.NoError(t, err)
	assert.Equal(t, "三体", c.Title)
	assert.Equal(t, []string{"刘慈欣"}, c.Authors)
	assert.Equal(t, "重庆出版社", c.Publisher)
	assert.Equal(t, "2008", c.Published)
	assert.Equal(t, 302, *c.PageCount)
	assert.Equal(t, "zh", c.Language)
	assert.Equal(t, "黑暗森林。", c.Description)
	assert.Equal(t, []string{"Science fiction"}, c.Tags)
	assert.Equal(t, "https://covers.openlibrary.org/b/id/777-L.jpg?default=false", c.CoverURL)
	assert.Equal(t, []string{"/api/books", "/isbn/9787536692930.json", "/works/OL1W.json"}, paths)
}

func TestOpenLibraryGetWorkFillsRepresentativeEditionAndFiltersTranslators(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/works/OL99W.json":
			fmt.Fprint(w, `{
				"key":"/works/OL99W",
				"title":"Three-Body",
				"description":{"value":"First contact."},
				"subjects":["Sci-Fi"],
				"authors":[
					{"author":{"key":"/authors/OL_TRANS"},"role":"Translator"},
					{"author":{"key":"/authors/OL_MAIN"},"type":{"key":"/type/author_role"}}
				]
			}`)
		case "/authors/OL_MAIN.json":
			fmt.Fprint(w, `{"name":"Liu Cixin"}`)
		case "/authors/OL_TRANS.json":
			t.Fatalf("translator must be filtered out when primary author exists")
		case "/works/OL99W/editions.json":
			assert.Equal(t, "5", r.URL.Query().Get("limit"))
			fmt.Fprint(w, `{"entries":[
				{"title":"Incomplete Audio","publishers":["AudioPub"]},
				{"title":"Complete Print","isbn_13":["9780765382030"],"publishers":["Tor Books"],"publish_date":"2014","number_of_pages":400,"languages":[{"key":"/languages/eng"}],"covers":[888]}
			]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ol := New(true, "ops@example.com")
	ol.Base = srv.URL
	ol.Covers = srv.URL
	ol.c.SetHTTPClient(srv.Client())
	ol.c.SetRateLimit(50)

	c, err := ol.Get(context.Background(), "OL99W")
	require.NoError(t, err)
	assert.Equal(t, []string{"Liu Cixin"}, c.Authors)
	assert.Equal(t, "9780765382030", c.ISBN)
	assert.Equal(t, "Tor Books", c.Publisher)
	assert.Equal(t, "2014", c.Published)
	assert.Equal(t, "en", c.Language)
	require.NotNil(t, c.PageCount)
	assert.Equal(t, 400, *c.PageCount)
	assert.Equal(t, srv.URL+"/b/id/888-L.jpg?default=false", c.CoverURL)

	for _, bad := range []string{"", ".", "..", "../editions", "isbn:../evil", "isbn:not-an-isbn"} {
		_, err = ol.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
