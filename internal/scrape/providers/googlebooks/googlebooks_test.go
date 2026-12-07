package googlebooks

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

func TestGoogleParsesVolumesHeaderKeyAndCleansCover(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.URL.Query().Get("key"), "API key must not be sent in query string")
		assert.Equal(t, "k1", r.Header.Get("X-Goog-Api-Key"))
		assert.Equal(t, "isbn:9787536692930", r.URL.Query().Get("q"))
		fmt.Fprint(w, `{"items":[{"id":"v1","volumeInfo":{"title":"三体","subtitle":"地球往事","authors":["刘慈欣"],"publisher":"重庆出版社",
			"publishedDate":"2008-01","description":"<p>A &amp; B</p>","pageCount":302,"language":"zh",
			"industryIdentifiers":[
				{"type":"ISBN_10","identifier":"7536692935"},
				{"type":"ISBN_13","identifier":"9787536692931"},
				{"type":"ISBN_13","identifier":"9787536692930"}
			],
			"imageLinks":{"thumbnail":"http://books.google.com/books/content?id=v1&zoom=1&edge=curl","small":"http://books.google.com/s.jpg?id=v1&edge=curl"}}}]}`)
	}))
	defer srv.Close()
	g := New("k1")
	g.Base = srv.URL
	g.c.SetHTTPClient(srv.Client())
	ok, _ := g.Enabled()
	require.True(t, ok)
	cands, err := g.Search(context.Background(), scrape.Query{ISBN: "9787536692930"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "三体: 地球往事", c.Title)
	assert.Equal(t, "9787536692930", c.ISBN, "prefers matching ISBN_13 when multiple exist")
	assert.Equal(t, "A & B", c.Description)
	assert.Equal(t, "https://books.google.com/s.jpg?id=v1", c.CoverURL, "largest size, https, no edge=curl")
	assert.Equal(t, 302, *c.PageCount)

	// Subtitle already included in title must not be duplicated.
	v := googleVolume{}
	v.VolumeInfo.Title = "Dune: Messiah"
	v.VolumeInfo.Subtitle = "Messiah"
	assert.Equal(t, "Dune: Messiah", v.candidate("").Title)

	ok, reason := New("").Enabled()
	assert.False(t, ok)
	assert.Contains(t, reason, "GOOGLE_BOOKS_KEY")
}

func TestGoogleSearchUnquotedSyntaxAndISBNFallback(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "k1", r.Header.Get("X-Goog-Api-Key"))
		q := r.URL.Query().Get("q")
		queries = append(queries, q)
		if q == "intitle:三体 inauthor:刘慈欣" {
			fmt.Fprint(w, `{"items":[{"id":"v2","volumeInfo":{"title":"三体","authors":["刘慈欣"]}}]}`)
			return
		}
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer srv.Close()
	g := New("k1")
	g.Base = srv.URL
	g.c.SetHTTPClient(srv.Client())
	g.c.SetRateLimit(50)

	_, err := g.Search(context.Background(), scrape.Query{Title: "Dune", Author: "Frank Herbert"})
	require.NoError(t, err)
	assert.Equal(t, "intitle:Dune inauthor:Frank Herbert", queries[0])

	queries = nil
	cands, err := g.Search(context.Background(), scrape.Query{ISBN: "9787536692930", Title: "三体", Author: "刘慈欣"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, []string{"isbn:9787536692930", "intitle:三体 inauthor:刘慈欣"}, queries)
}

func TestGoogleErrorClassificationAndKeyRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/volumes/quota403":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"errors":[{"reason":"dailyLimitExceeded"}]}}`)
		case "/volumes/rate403":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"errors":[{"reason":"rateLimitExceeded"}]}}`)
		case "/volumes/badkey400":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key."}}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "boom secret-key-xyz")
		}
	}))
	defer srv.Close()

	g := New("secret-key-xyz")
	g.Base = srv.URL
	g.c.SetHTTPClient(srv.Client())
	g.c.SetRateLimit(50)

	_, err := g.Get(context.Background(), "quota403")
	var pe *scrape.PauseError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, http.StatusForbidden, pe.StatusCode)
	g.ResetPause()

	_, err = g.Get(context.Background(), "rate403")
	require.ErrorAs(t, err, &pe)
	g.ResetPause()

	_, err = g.Get(context.Background(), "badkey400")
	var ae *scrape.AuthError
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, http.StatusBadRequest, ae.StatusCode)

	_, err = g.Search(context.Background(), scrape.Query{ISBN: "9787536692930"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-key-xyz")

	// Unreachable host wraps *url.Error which must also be redacted.
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	g2 := New("secret-key-xyz")
	g2.Base = deadURL
	g2.c.SetHTTPClient(dead.Client())
	_, err = g2.Search(context.Background(), scrape.Query{ISBN: "9787536692930"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-key-xyz")

	for _, bad := range []string{"", ".", "..", "a/b", "id?x=1"} {
		_, err = g.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
