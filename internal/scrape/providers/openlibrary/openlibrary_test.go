package openlibrary

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
		case strings.HasPrefix(r.URL.Path, "/works/"):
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
