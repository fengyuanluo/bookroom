package hardcover

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

func TestHardcoverSendsBearerParsesRichFieldsAndAuthErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer secret-tok", r.Header.Get("Authorization"))
		var body struct {
			Query     string
			Variables map[string]any
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Contains(t, body.Query, "book_series")
		assert.Contains(t, body.Query, "cached_tags")
		assert.Equal(t, "9780765382030", body.Variables["isbn"])
		fmt.Fprint(w, `{"data":{"editions":[{
			"isbn_13":"9780765382030",
			"subtitle":"Remembrance of Earth's Past",
			"release_date":"2014-11-11",
			"pages":400,
			"publisher":{"name":"Tor"},
			"language":{"code2":"en"},
			"image":{"url":"https://img/edition.jpg"},
			"book":{
				"id":7,
				"title":"The Three-Body Problem",
				"pages":390,
				"slug":"tbp",
				"image":{"url":"https://img/book.jpg"},
				"book_series":[{"position":1,"series":{"name":"Remembrance of Earth's Past"}}],
				"cached_tags":{"Genre":[{"tag":"Science Fiction"}],"Mood":[{"tag":"Cerebral"}]},
				"contributions":[
					{"contribution":"Author","author":{"name":"Liu Cixin"}},
					{"contribution":"Translator","author":{"name":"Ken Liu"}}
				]
			}
		}]}}`)
	}))
	defer srv.Close()
	h := New("secret-tok")
	h.Endpoint = srv.URL
	h.c.SetHTTPClient(srv.Client())
	h.c.SetRateLimit(50)
	cands, err := h.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "7:9780765382030", c.ProviderID)
	assert.Equal(t, "The Three-Body Problem: Remembrance of Earth's Past", c.Title)
	assert.Equal(t, "Tor", c.Publisher)
	assert.Equal(t, "2014-11-11", c.Published)
	assert.Equal(t, "en", c.Language)
	assert.Equal(t, 400, *c.PageCount)
	assert.Equal(t, "https://img/edition.jpg", c.CoverURL)
	assert.Equal(t, []string{"Liu Cixin"}, c.Authors, "translator filtered out when Author present")
	assert.Equal(t, "Remembrance of Earth's Past", c.Series)
	require.NotNil(t, c.SeriesIndex)
	assert.InDelta(t, 1.0, *c.SeriesIndex, 1e-9)
	assert.Equal(t, []string{"Science Fiction", "Cerebral"}, c.Tags)
	assert.Equal(t, "https://hardcover.app/books/tbp", c.SourceURL)

	// HTTP 401 -> *scrape.AuthError
	bad401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"invalid_token"}`)
	}))
	defer bad401.Close()
	h.Endpoint = bad401.URL
	h.c.SetHTTPClient(bad401.Client())
	_, err = h.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	var ae *scrape.AuthError
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, http.StatusUnauthorized, ae.StatusCode)

	// HTTP 403 -> *scrape.AuthError
	bad403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"forbidden"}`)
	}))
	defer bad403.Close()
	h.Endpoint = bad403.URL
	h.c.SetHTTPClient(bad403.Client())
	_, err = h.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, http.StatusForbidden, ae.StatusCode)

	// GraphQL invalid token -> *scrape.AuthError
	badGQL := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"errors":[{"message":"invalid token"}]}`)
	}))
	defer badGQL.Close()
	h.Endpoint = badGQL.URL
	h.c.SetHTTPClient(badGQL.Client())
	_, err = h.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	require.ErrorAs(t, err, &ae)
	assert.ErrorContains(t, err, "invalid token")
}

func TestHardcoverISBN10FallbackAndTitleSearchMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string
			Variables map[string]any
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if strings.Contains(body.Query, "where: {isbn_13:") {
			fmt.Fprint(w, `{"data":{"editions":[]}}`)
			return
		}
		if strings.Contains(body.Query, "where: {isbn_10:") {
			assert.Equal(t, "0765382032", body.Variables["isbn"])
			fmt.Fprint(w, `{"data":{"editions":[{"isbn_10":"0765382032","publisher":{"name":"Tor Fallback"},
				"book":{"id":7,"title":"The Three-Body Problem","contributions":[{"contribution":"Translator","author":{"name":"Fallback Only"}}]}}]}}`)
			return
		}
		fmt.Fprint(w, `{"data":{"search":{"results":{"hits":[{"document":{
			"id":7,
			"title":"Dune",
			"subtitle":"Dune Chronicles #1",
			"description":"<p>Desert planet.</p>",
			"author_names":["Frank Herbert"],
			"isbns":["9780441172719"],
			"release_date":"1965-08-01",
			"pages":412,
			"slug":"dune",
			"image":{"url":"https://img/dune.jpg"},
			"genres":["Science Fiction"],
			"tags":["Classic"],
			"publisher_names":["Chilton Books"],
			"featured_series":{"position":1,"series":{"name":"Dune Chronicles"}}
		}}]}}}}`)
	}))
	defer srv.Close()
	h := New("secret-tok")
	h.Endpoint = srv.URL
	h.c.SetHTTPClient(srv.Client())
	h.c.SetRateLimit(50)

	cands, err := h.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, "Tor Fallback", cands[0].Publisher)
	assert.Equal(t, "9780765382030", cands[0].ISBN)
	assert.Equal(t, []string{"Fallback Only"}, cands[0].Authors, "falls back when all contributions filtered")

	titleCands, err := h.Search(context.Background(), scrape.Query{Title: "Dune", Author: "Frank Herbert"})
	require.NoError(t, err)
	require.Len(t, titleCands, 1)
	tc := titleCands[0]
	assert.Equal(t, "Dune: Dune Chronicles #1", tc.Title)
	assert.Equal(t, "Desert planet.", tc.Description)
	assert.Equal(t, "Chilton Books", tc.Publisher)
	assert.Equal(t, "Dune Chronicles", tc.Series)
	assert.Equal(t, []string{"Science Fiction", "Classic"}, tc.Tags)
}

func TestHardcoverGetSelectsBestEditionAndFiltersByISBN(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string
			Variables map[string]any
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if _, hasISBN := body.Variables["isbn"]; hasISBN {
			if strings.Contains(body.Query, "isbn_13") {
				assert.Equal(t, "9780765382030", body.Variables["isbn"])
				fmt.Fprint(w, `{"data":{"books_by_pk":{"id":7,"title":"The Three-Body Problem","description":"<p>A &amp; <em>B</em></p>",
					"editions":[{"isbn_13":"9780765382030","publisher":{"name":"Matched Edition"},"language":{"code2":"en"}}]}}}`)
				return
			}
		}
		assert.Contains(t, body.Query, "editions(limit: 5, order_by: {users_count: desc})")
		fmt.Fprint(w, `{"data":{"books_by_pk":{"id":7,"title":"The Three-Body Problem","pages":390,"slug":"tbp",
			"contributions":[{"author":{"name":"Liu Cixin"}}],
			"editions":[
				{"publisher":{"name":"Incomplete"}},
				{"isbn_13":"9780765382030","publisher":{"name":"Tor Books"},"language":{"code3":"eng"},"release_date":"2014","pages":400}
			]}}}`)
	}))
	defer srv.Close()
	h := New("secret-tok")
	h.Endpoint = srv.URL
	h.c.SetHTTPClient(srv.Client())
	h.c.SetRateLimit(50)

	c, err := h.Get(context.Background(), "7")
	require.NoError(t, err)
	assert.Equal(t, "Tor Books", c.Publisher)
	assert.Equal(t, "9780765382030", c.ISBN)
	assert.Equal(t, "en", c.Language)
	assert.Equal(t, 400, *c.PageCount)

	c2, err := h.Get(context.Background(), "7:9780765382030")
	require.NoError(t, err)
	assert.Equal(t, "Matched Edition", c2.Publisher)
	assert.Equal(t, "en", c2.Language)
	assert.Equal(t, "A & B", c2.Description)

	for _, bad := range []string{"", ".", "..", "-1", "+7"} {
		_, err = h.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
