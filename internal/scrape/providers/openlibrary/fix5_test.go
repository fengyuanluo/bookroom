package openlibrary

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// F-37: author fetches are bounded-parallel and preserve order.
func TestOpenLibraryAuthorsParallelOrdered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/works/OL1W.json":
			var authors []string
			for i := 0; i < 3; i++ {
				authors = append(authors, fmt.Sprintf(`{"author":{"key":"/authors/OL%dA"}}`, i))
			}
			fmt.Fprintf(w, `{"key":"/works/OL1W","title":"T","authors":[%s]}`, strings.Join(authors, ","))
		case strings.HasPrefix(r.URL.Path, "/authors/"):
			time.Sleep(80 * time.Millisecond)
			name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/authors/"), ".json")
			fmt.Fprintf(w, `{"name":"Author %s"}`, name)
		case r.URL.Path == "/works/OL1W/editions.json":
			fmt.Fprint(w, `{"entries":[]}`)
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

	start := time.Now()
	c, err := ol.Get(context.Background(), "OL1W")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"Author OL0A", "Author OL1A", "Author OL2A",
	}, c.Authors)
	// Serial would be >=240ms of author latency alone.
	assert.Less(t, time.Since(start), 200*time.Millisecond)
}
