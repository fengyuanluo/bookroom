package openalex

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

func TestOpenAlexSearchGetAndAbstractReconstruction(t *testing.T) {
	var gotAPIKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.URL.Query().Get("api_key")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/works":
			_, _ = fmt.Fprint(w, `{
				"results": [{
					"id": "https://openalex.org/W2403659235",
					"title": "Designing Data-Intensive Applications",
					"publication_year": 2017,
					"publication_date": "2017-03-16",
					"language": "en",
					"authorships": [{"author": {"display_name": "Martin Kleppmann"}}],
					"primary_location": {"source": {"display_name": "O'Reilly Media"}},
					"topics": [{"display_name": "Distributed systems"}],
					"concepts": [{"display_name": "Computer science"}, {"display_name": "Distributed systems"}],
					"abstract_inverted_index": {
						"Data": [0],
						"at": [1],
						"scale": [2],
						"is": [3],
						"hard.": [4]
					}
				}]
			}`)
		case "/works/W2403659235":
			_, _ = fmt.Fprint(w, `{
				"id": "https://openalex.org/W2403659235",
				"display_name": "Designing Data-Intensive Applications",
				"publication_year": 2017,
				"primary_location": {"raw_source_name": "O'Reilly Media"},
				"abstract_inverted_index": {"Hello": [0], "world": [1]}
			}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(true, "secret-oa-key-123", "ops@example.com")
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Designing Data-Intensive Applications"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, "secret-oa-key-123", gotAPIKey)

	c := cands[0]
	assert.Equal(t, "openalex", c.Provider)
	assert.Equal(t, "W2403659235", c.ProviderID)
	assert.Equal(t, "Designing Data-Intensive Applications", c.Title)
	assert.Equal(t, []string{"Martin Kleppmann"}, c.Authors)
	assert.Equal(t, "O'Reilly Media", c.Publisher)
	assert.Equal(t, "2017-03-16", c.Published)
	assert.Equal(t, "en", c.Language)
	assert.Equal(t, "Data at scale is hard.", c.Description)
	assert.Equal(t, []string{"Distributed systems", "Computer science"}, c.Tags)

	got, err := p.Get(context.Background(), "https://openalex.org/W2403659235")
	require.NoError(t, err)
	assert.Equal(t, "Hello world", got.Description)
	assert.Equal(t, "2017", got.Published)

	// Search with ISBN must not forge c.ISBN when OpenAlex returns no ISBN.
	byISBN, err := p.Search(context.Background(), scrape.Query{ISBN: "9781449373320"})
	require.NoError(t, err)
	require.Len(t, byISBN, 1)
	assert.Empty(t, byISBN[0].ISBN)

	for _, bad := range []string{"", ".", "..", "../../works", "W1?x=1"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}

func TestOpenAlexRateLimit429AndSecretRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	p := New(true, "super-secret-oa-key", "")
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())

	_, err := p.Search(context.Background(), scrape.Query{Title: "Test"})
	var pe *scrape.PauseError
	require.True(t, errors.As(err, &pe))
	assert.Equal(t, http.StatusTooManyRequests, pe.StatusCode)
	assert.NotContains(t, err.Error(), "super-secret-oa-key")
}
