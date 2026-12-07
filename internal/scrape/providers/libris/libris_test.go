package libris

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

func TestLibrisSearchAndGetMixedTypes(t *testing.T) {
	var queries []string
	var counts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query().Get("query"))
		counts = append(counts, r.URL.Query().Get("n"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{
			"xsearch": {
				"from": 1,
				"to": 2,
				"records": 2,
				"list": [
					{
						"identifier": "http://libris.kb.se/bib/123456",
						"title": "Pippi Långstrump",
						"creator": "Astrid Lindgren",
						"publisher": ["", "Rabén & Sjögren"],
						"date": ["[2014]", "2014"],
						"isbn": ["9789129657326"],
						"language": "swe",
						"subject": ["Barnböcker", "Klassiker"]
					},
					{
						"identifier": "http://libris.kb.se/bib/789012",
						"title": ["Pippi i Söderhavet"],
						"creator": ["Astrid Lindgren", "Ingrid Vang Nyman"],
						"publisher": "Rabén & Sjögren",
						"date": "2020",
						"isbn": "9789129657333",
						"language": ["swe"]
					}
				]
			}
		}`)
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{ISBN: "9789129657326"})
	require.NoError(t, err)
	require.Len(t, cands, 2)
	assert.Equal(t, "ISBN:9789129657326", queries[0])

	assert.Equal(t, "123456", cands[0].ProviderID)
	assert.Equal(t, "Pippi Långstrump", cands[0].Title)
	assert.Equal(t, []string{"Astrid Lindgren"}, cands[0].Authors)
	assert.Equal(t, "Rabén & Sjögren", cands[0].Publisher)
	assert.Equal(t, "2014", cands[0].Published)
	assert.Equal(t, "9789129657326", cands[0].ISBN)
	assert.Equal(t, "sv", cands[0].Language)
	assert.Equal(t, []string{"Barnböcker", "Klassiker"}, cands[0].Tags)

	assert.Equal(t, "Pippi i Söderhavet", cands[1].Title)
	assert.Equal(t, []string{"Astrid Lindgren", "Ingrid Vang Nyman"}, cands[1].Authors)
	assert.Equal(t, "2020", cands[1].Published)

	got, err := p.Get(context.Background(), "http://libris.kb.se/bib/123456")
	require.NoError(t, err)
	assert.Equal(t, "ONR:123456", queries[1])
	assert.Equal(t, []string{"10", "1"}, counts)
	assert.Equal(t, "Pippi Långstrump", got.Title)

	_, err = p.queryXSearch(context.Background(), "test", 25, "")
	require.NoError(t, err)
	assert.Equal(t, "25", counts[2])

	for _, bad := range []string{"", ".", "..", "123/../../x"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}

func TestLibrisDisabledByDefault(t *testing.T) {
	ok, _ := New(false).Enabled()
	assert.False(t, ok)
}
