package isbndb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

func TestISBNdbRegistryAndEnabled(t *testing.T) {
	rp, ok := scrape.LookupRegistered("isbndb")
	require.True(t, ok)
	assert.Equal(t, 60, rp.Descriptor.DefaultPriority)
	assert.True(t, rp.Descriptor.DefaultEnabled)
	assert.True(t, rp.Descriptor.RequiresAuth)
	assert.Equal(t, []string{"BOOKROOM_ISBNDB_KEY"}, rp.Descriptor.AuthEnvVars)

	pEmpty, err := rp.Factory(scrape.RuntimeConfig{})
	require.NoError(t, err)
	ok, reason := pEmpty.Enabled()
	assert.False(t, ok)
	assert.Equal(t, "set BOOKROOM_ISBNDB_KEY", reason)

	pKey, err := rp.Factory(scrape.RuntimeConfig{
		Env: func(k string) string {
			if k == "BOOKROOM_ISBNDB_KEY" {
				return "secret-isbndb-key"
			}
			return ""
		},
	})
	require.NoError(t, err)
	ok, reason = pKey.Enabled()
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestISBNdbSearchAndGet(t *testing.T) {
	const testKey = "test-isbndb-secret-999"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, testKey, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/book/9780765382030":
			fmt.Fprint(w, `{
				"book": {
					"title": "The Three-Body Problem",
					"title_long": "The Three-Body Problem (Remembrance of Earth's Past)",
					"isbn": "0765382032",
					"isbn13": "9780765382030",
					"authors": ["Cixin Liu"],
					"publisher": "Tor Books",
					"date_published": "2016-01-12",
					"pages": 416,
					"language": "en",
					"synopsis": "<p>First contact sci-fi.</p>",
					"subjects": ["Science Fiction", "Hugo Award"],
					"image": "https://images.isbndb.com/covers/03/03/9780765382030.jpg"
				}
			}`)
		case "/books/The Three-Body Problem":
			fmt.Fprint(w, `{
				"total": 1,
				"books": [{
					"title": "The Three-Body Problem",
					"isbn13": "9780765382030",
					"authors": ["Cixin Liu"],
					"publisher": "Tor Books",
					"date_published": "2016-01-12",
					"overview": "Translated by Ken Liu."
				}]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(testKey)
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "isbndb", c.Provider)
	assert.Equal(t, "9780765382030", c.ISBN)
	assert.Equal(t, "The Three-Body Problem (Remembrance of Earth's Past)", c.Title)
	assert.Equal(t, []string{"Cixin Liu"}, c.Authors)
	assert.Equal(t, "Tor Books", c.Publisher)
	assert.Equal(t, "2016-01-12", c.Published)
	require.NotNil(t, c.PageCount)
	assert.Equal(t, 416, *c.PageCount)
	assert.Equal(t, "en", c.Language)
	assert.Equal(t, "First contact sci-fi.", c.Description)
	assert.Equal(t, []string{"Science Fiction", "Hugo Award"}, c.Tags)
	assert.Equal(t, "https://images.isbndb.com/covers/03/03/9780765382030.jpg", c.CoverURL)

	titleCands, err := p.Search(context.Background(), scrape.Query{Title: "The Three-Body Problem"})
	require.NoError(t, err)
	require.Len(t, titleCands, 1)
	assert.Equal(t, "Translated by Ken Liu.", titleCands[0].Description)

	for _, bad := range []string{"", ".", "..", "a/b", "id?x=1"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}

func TestISBNdbErrorClassificationAndRedaction(t *testing.T) {
	const secretKey = "super-secret-isbndb-key"
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprintf("http_%d", code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				fmt.Fprintf(w, `{"message":"invalid key %s"}`, secretKey)
			}))
			defer srv.Close()

			p := New(secretKey)
			p.Base = srv.URL
			p.c.SetHTTPClient(srv.Client())
			_, err := p.Get(context.Background(), "9780765382030")
			var ae *scrape.AuthError
			require.True(t, errors.As(err, &ae))
			assert.Equal(t, code, ae.StatusCode)
			assert.NotContains(t, err.Error(), secretKey)
			assert.Contains(t, err.Error(), "[REDACTED]")
		})
	}

	t.Run("http_429", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		p := New(secretKey)
		p.Base = srv.URL
		p.c.SetHTTPClient(srv.Client())
		_, err := p.Get(context.Background(), "9780765382030")
		var pe *scrape.PauseError
		require.True(t, errors.As(err, &pe))
		assert.Equal(t, http.StatusTooManyRequests, pe.StatusCode)
	})
}
