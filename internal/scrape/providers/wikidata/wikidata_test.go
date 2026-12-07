package wikidata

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

func TestWikidataRegistryAndDescriptor(t *testing.T) {
	rp, ok := scrape.LookupRegistered("wikidata")
	require.True(t, ok)
	assert.Equal(t, 310, rp.Descriptor.DefaultPriority)
	assert.False(t, rp.Descriptor.DefaultEnabled)
	assert.Equal(t, scrape.RiskCommunity, rp.Descriptor.RiskLevel)

	p, err := rp.Factory(scrape.RuntimeConfig{})
	require.NoError(t, err)
	enabled, _ := p.Enabled()
	assert.False(t, enabled)
	assert.False(t, rp.Descriptor.Capabilities.ISBN)
	assert.Empty(t, rp.Descriptor.SampleQuery.Author)
}

func TestWikidataSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, defaultUserAgent, r.Header.Get("User-Agent"))
		q := r.URL.Query()
		switch q.Get("action") {
		case "wbsearchentities":
			assert.Equal(t, "The Three-Body Problem", q.Get("search"))
			fmt.Fprint(w, `{
				"search": [{"id": "Q607112", "label": "The Three-Body Problem", "description": "science fiction novel by Liu Cixin"}]
			}`)
		case "wbgetentities":
			ids := q.Get("ids")
			switch ids {
			case "Q607112":
				fmt.Fprint(w, `{
					"entities": {
						"Q607112": {
							"id": "Q607112",
							"labels": {"en": {"language": "en", "value": "The Three-Body Problem"}},
							"descriptions": {"en": {"language": "en", "value": "science fiction novel by Liu Cixin"}},
							"claims": {
								"P1476": [{"mainsnak": {"datavalue": {"type": "monolingualtext", "value": {"text": "三体", "language": "zh"}}}}],
								"P50": [{"mainsnak": {"datavalue": {"type": "wikibase-entityid", "value": {"id": "Q607588"}}}}],
								"P123": [{"mainsnak": {"datavalue": {"type": "wikibase-entityid", "value": {"id": "Q12345"}}}, "qualifiers": {"P1932": [{"datavalue": {"type": "string", "value": "Chongqing Press"}}]}}],
								"P212": [{"mainsnak": {"datavalue": {"type": "string", "value": "978-0-7653-8203-0"}}}],
								"P577": [{"mainsnak": {"datavalue": {"type": "time", "value": {"time": "+2006-00-00T00:00:00Z"}}}}],
								"P18": [{"mainsnak": {"datavalue": {"type": "string", "value": "Three Body Cover.jpg"}}}]
							}
						}
					}
				}`)
			case "Q607588":
				fmt.Fprint(w, `{
					"entities": {
						"Q607588": {
							"id": "Q607588",
							"labels": {"en": {"language": "en", "value": "Liu Cixin"}}
						}
					}
				}`)
			case "Q9999999":
				fmt.Fprint(w, `{"entities": {"Q9999999": {"id": "Q9999999", "missing": ""}}}`)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(true)
	p.Endpoint = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "The Three-Body Problem", Author: "Liu Cixin"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "wikidata", c.Provider)
	assert.Equal(t, "Q607112", c.ProviderID)
	assert.Equal(t, "三体", c.Title)
	assert.Equal(t, []string{"Liu Cixin"}, c.Authors)
	assert.Equal(t, "Chongqing Press", c.Publisher)
	assert.Equal(t, "9780765382030", c.ISBN)
	assert.Equal(t, "2006", c.Published)
	assert.Equal(t, "https://commons.wikimedia.org/wiki/Special:FilePath/Three_Body_Cover.jpg?width=600", c.CoverURL)
	assert.Equal(t, "https://www.wikidata.org/wiki/Q607112", c.SourceURL)

	got, err := p.Get(context.Background(), "Q607112")
	require.NoError(t, err)
	assert.Equal(t, "三体", got.Title)

	_, err = p.Get(context.Background(), "Q9999999")
	assert.ErrorIs(t, err, scrape.ErrNotFound)

	for _, bad := range []string{"", ".", "..", "Q1|Q2", "a/b"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
