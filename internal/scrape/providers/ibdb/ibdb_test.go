package ibdb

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

func TestIBDBRegistryAndDescriptor(t *testing.T) {
	rp, ok := scrape.LookupRegistered("ibdb")
	require.True(t, ok)
	assert.Equal(t, 40, rp.Descriptor.DefaultPriority)
	assert.True(t, rp.Descriptor.DefaultEnabled)
	assert.Equal(t, scrape.RiskCommunity, rp.Descriptor.RiskLevel)

	p, err := rp.Factory(scrape.RuntimeConfig{})
	require.NoError(t, err)
	enabled, reason := p.Enabled()
	assert.True(t, enabled)
	assert.Empty(t, reason)
}

func TestIBDBSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/search", r.URL.Path)
		q := r.URL.Query().Get("q")
		if q == "missing-id" {
			fmt.Fprint(w, `{"status":"ok","books":[]}`)
			return
		}
		fmt.Fprint(w, `{
			"status": "ok",
			"books": [{
				"id": "ce8f8dec-0687-4c78-b5b8-5686862a48f3",
				"title": "Dune",
				"longTitle": "Dune (40th Anniversary Edition)",
				"isbn13": "9780441172719",
				"authors": [
					{"id": "1", "name": "9780593098233, 9780441172719"},
					{"id": "2", "name": "Frank Herbert"}
				],
				"synopsis": "Epic science fiction.<br/><br/>Set on Arrakis.",
				"publicationDate": "2020-10-27",
				"publisher": "Ace Books",
				"editions": [{"id": "ed1", "isbn13": "9780441172719"}],
				"image": {"id": "img1", "url": "https://images.isbndb.com/covers/4999173482771.jpg"},
				"language": "en",
				"pages": 688
			}]
		}`)
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL

	cands, err := p.Search(context.Background(), scrape.Query{ISBN: "9780441172719"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "ibdb", c.Provider)
	assert.Equal(t, "ce8f8dec-0687-4c78-b5b8-5686862a48f3", c.ProviderID)
	assert.Equal(t, "Dune", c.Title)
	assert.Equal(t, []string{"Frank Herbert"}, c.Authors)
	assert.Equal(t, "Epic science fiction.\n\nSet on Arrakis.", c.Description)
	assert.Equal(t, "2020-10-27", c.Published)
	assert.Equal(t, "Ace Books", c.Publisher)
	assert.Equal(t, "9780441172719", c.ISBN)
	assert.Equal(t, "en", c.Language)
	require.NotNil(t, c.PageCount)
	assert.Equal(t, 688, *c.PageCount)
	assert.Equal(t, "https://images.isbndb.com/covers/4999173482771.jpg", c.CoverURL)

	got, err := p.Get(context.Background(), "ce8f8dec-0687-4c78-b5b8-5686862a48f3")
	require.NoError(t, err)
	assert.Equal(t, "Dune", got.Title)

	_, err = p.Get(context.Background(), "missing-id")
	assert.ErrorIs(t, err, scrape.ErrNotFound)
}
