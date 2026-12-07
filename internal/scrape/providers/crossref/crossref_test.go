package crossref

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

func TestCrossrefSearchAndGet(t *testing.T) {
	var gotUA string
	var gotFilter string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/works":
			gotFilter = r.URL.Query().Get("filter")
			_, _ = fmt.Fprint(w, `{
				"status": "ok",
				"message": {
					"items": [{
						"DOI": "10.1007/978-3-030-50026-9",
						"URL": "https://doi.org/10.1007/978-3-030-50026-9",
						"title": ["Distributed Systems"],
						"subtitle": ["Principles and Paradigms"],
						"author": [{"given": "Maarten", "family": "van Steen"}, {"given": "Andrew S.", "family": "Tanenbaum"}],
						"publisher": "Springer",
						"published-print": {"date-parts": [[2023, 5, 1]]},
						"ISBN": ["978-3-030-50025-2", "9783030500269"],
						"abstract": "<jats:p>A <jats:italic>comprehensive</jats:italic> guide &amp; reference.</jats:p>",
						"subject": ["Computer Science", "Distributed Computing", "Computer Science"],
						"language": "en"
					}]
				}
			}`)
		case "/works/10.1007/978-3-030-50026-9":
			_, _ = fmt.Fprint(w, `{
				"status": "ok",
				"message": {
					"DOI": "10.1007/978-3-030-50026-9",
					"title": ["Distributed Systems"],
					"publisher": "Springer",
					"issued": {"date-parts": [[2023]]},
					"ISBN": ["9783030500269"]
				}
			}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(true, "ops@example.com")
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{ISBN: "9783030500269"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Contains(t, gotUA, "mailto:ops@example.com")
	assert.Equal(t, "isbn:9783030500269", gotFilter)

	c := cands[0]
	assert.Equal(t, "crossref", c.Provider)
	assert.Equal(t, "10.1007/978-3-030-50026-9", c.ProviderID)
	assert.Equal(t, "Distributed Systems: Principles and Paradigms", c.Title)
	assert.Equal(t, []string{"Maarten van Steen", "Andrew S. Tanenbaum"}, c.Authors)
	assert.Equal(t, "Springer", c.Publisher)
	assert.Equal(t, "2023-05-01", c.Published)
	assert.Equal(t, "9783030500269", c.ISBN)
	assert.Equal(t, "A comprehensive guide & reference.", c.Description)
	assert.Equal(t, []string{"Computer Science", "Distributed Computing"}, c.Tags)
	assert.Equal(t, "en", c.Language)

	got, err := p.Get(context.Background(), "https://doi.org/10.1007/978-3-030-50026-9")
	require.NoError(t, err)
	assert.Equal(t, "Distributed Systems", got.Title)
	assert.Equal(t, "2023", got.Published)

	for _, bad := range []string{"", ".", "..", "../../members?x=1", "10.1000/../evil", "10.1000/a#b"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}

func TestCrossrefDisabledByDefault(t *testing.T) {
	p := New(false, "")
	ok, _ := p.Enabled()
	assert.False(t, ok)
}
