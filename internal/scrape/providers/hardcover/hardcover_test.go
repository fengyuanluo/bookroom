package hardcover

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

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
	h := New("tok")
	h.Endpoint = srv.URL
	cands, err := h.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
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
	_, err = h.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	assert.ErrorContains(t, err, "invalid token")
}

func TestHardcoverGetRetainsEditionPublisherAndFiltersByISBN(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string
			Variables map[string]any
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if _, hasISBN := body.Variables["isbn"]; hasISBN {
			assert.Contains(t, body.Query, `where: {isbn_13: {_eq: $isbn}}, limit: 1`)
			assert.Equal(t, "9780765382030", body.Variables["isbn"])
			fmt.Fprint(w, `{"data":{"books_by_pk":{"id":7,"title":"The Three-Body Problem","description":"<p>A &amp; <em>B</em></p>",
				"editions":[{"isbn_13":"9780765382030","publisher":{"name":"Matched Edition"}}]}}}`)
			return
		}
		assert.Contains(t, body.Query, "editions(limit: 1)")
		fmt.Fprint(w, `{"data":{"books_by_pk":{"id":7,"title":"The Three-Body Problem","pages":400,"slug":"tbp",
			"contributions":[{"author":{"name":"Liu Cixin"}}],
			"editions":[{"isbn_13":"9780765382030","publisher":{"name":"Tor Books"}}]}}}`)
	}))
	defer srv.Close()
	h := New("tok")
	h.Endpoint = srv.URL

	c, err := h.Get(context.Background(), "7")
	require.NoError(t, err)
	assert.Equal(t, "Tor Books", c.Publisher)
	assert.Equal(t, "9780765382030", c.ISBN)

	c2, err := h.Get(context.Background(), "7:9780765382030")
	require.NoError(t, err)
	assert.Equal(t, "Matched Edition", c2.Publisher)
	assert.Equal(t, "A & B", c2.Description)
}
