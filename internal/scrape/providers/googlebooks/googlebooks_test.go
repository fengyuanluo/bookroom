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
	g := New("k1")
	g.Base = srv.URL
	ok, _ := g.Enabled()
	require.True(t, ok)
	cands, err := g.Search(context.Background(), scrape.Query{ISBN: "9787536692930"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "三体", c.Title)
	assert.Equal(t, "9787536692930", c.ISBN)
	assert.Equal(t, "A & B", c.Description)
	assert.Equal(t, "https://books.google.com/s.jpg", c.CoverURL, "largest size, https")
	assert.Equal(t, 302, *c.PageCount)
	ok, reason := New("").Enabled()
	assert.False(t, ok)
	assert.Contains(t, reason, "GOOGLE_BOOKS_KEY")
}

func TestGoogleSearchUsesSpaceBeforeInauthor(t *testing.T) {
	var gotQ, gotRaw string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQ = r.URL.Query().Get("q")
		gotRaw = r.URL.RawQuery
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer srv.Close()
	g := New("k1")
	g.Base = srv.URL
	_, err := g.Search(context.Background(), scrape.Query{Title: "Dune", Author: "Frank Herbert"})
	require.NoError(t, err)
	assert.Equal(t, `intitle:"Dune" inauthor:"Frank Herbert"`, gotQ)
	assert.NotContains(t, gotRaw, "%2Binauthor")
}

func TestGoogleRedactsKeyOnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "boom secret-key-xyz")
	}))
	defer srv.Close()
	g := New("secret-key-xyz")
	g.Base = srv.URL
	_, err := g.Search(context.Background(), scrape.Query{ISBN: "9787536692930"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-key-xyz")

	// Unreachable host wraps *url.Error containing ?key=... which must also be redacted.
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	g2 := New("secret-key-xyz")
	g2.Base = deadURL
	_, err = g2.Search(context.Background(), scrape.Query{ISBN: "9787536692930"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-key-xyz")
}
