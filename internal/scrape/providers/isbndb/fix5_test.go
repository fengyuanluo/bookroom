package isbndb

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

// F-37: Search(isbn) followed by Get(isbn) hits the upstream once.
func TestISBNdbSearchThenGetUsesCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"book":{"title":"Dune","isbn13":"9780765382030","authors":["Frank Herbert"]}}`)
	}))
	defer srv.Close()
	p := New("key")
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	full, err := p.Get(context.Background(), "9780765382030")
	require.NoError(t, err)
	assert.Equal(t, "Dune", full.Title)
	assert.Equal(t, int32(1), hits.Load(), "Search+Get for one ISBN must not duplicate the upstream call")
}
